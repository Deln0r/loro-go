package loro

import (
	"encoding/base64"
	"strings"
	"testing"
)

// FuzzDocumentImport imports hostile blobs, resealed past the checksum, into
// a Document: once into an empty one, which takes a snapshot whole, and once
// after an edit, so that a blob's changes may wait for each other, be
// trimmed and be merged into the change store. An import either fails or
// leaves a document that reads, edits, marks, moves, nests containers and
// exports without panicking, whose handles and JSON agree, and whose export
// another Document imports to the same JSON.
func FuzzDocumentImport(f *testing.F) {
	seedFuzz(f, ".update.bin")
	seedFuzz(f, ".snapshot.bin")
	for _, s := range append(loadScripts(f, "script_named.json"), loadScripts(f, "script_struct_named.json")...) {
		for _, b := range s.Blobs {
			if blob, err := base64.StdEncoding.DecodeString(b); err == nil && len(blob) < 1<<14 {
				f.Add(blob)
			}
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		blob := reseal(data)
		for _, edit := range []bool{false, true} {
			d := NewDocument(9)
			if edit {
				_ = d.Text("t").Insert(0, "x")
				_ = d.Map("m").Set("k", int64(1))
			}
			if err := d.Import(blob); err != nil {
				continue
			}
			_ = d.Import(blob)
			if _, err := d.JSON(); err != nil {
				continue
			}
			t1 := d.Text("t")
			_ = t1.Insert(t1.Len(), "y")
			if n := t1.Len(); n > 1 {
				_ = t1.Mark(0, n, "bold", true)
				_ = t1.Unmark(n/2, n, "link")
				_ = t1.Insert(n/2, "z")
				_ = t1.Delete(0, 1)
			}
			if _, err := t1.Delta(); err != nil {
				t.Fatalf("delta after a successful import: %v", err)
			}
			l := d.List("l")
			_ = l.Insert(l.Len(), int64(2))
			fuzzStructures(t, d)
			out, err := d.ExportUpdates()
			if err != nil {
				t.Fatalf("export after a successful import: %v", err)
			}
			want, err := d.JSON()
			if err != nil {
				t.Fatalf("JSON after an export: %v", err)
			}
			twoKinds, forged := rootsOfTwoKinds(d), lamportsForged(out)
			fuzzHandlesAgree(t, d, want, twoKinds)
			again := NewDocument(10)
			if err := again.Import(out); err != nil {
				excused := lamportsTie(out) && strings.Contains(err.Error(), "skips counters") ||
					forged && strings.Contains(err.Error(), "had not seen")
				if !excused {
					t.Fatalf("a Document refuses another's export: %v", err)
				}
				continue
			}
			got, err := again.JSON()
			if err != nil {
				t.Fatalf("JSON of a Document that imported another's export: %v", err)
			}
			if !forged && !lamportsTie(out) && !sameRoots(want, got, twoKinds) {
				t.Fatalf("a Document reads another's export as\n%v\nnot\n%v", got, want)
			}
		}
	})
}

// sameRoots compares two documents' JSON, less the roots to skip. A root
// that is there and empty is the same as one that is not: a document also
// shows the roots a snapshot or a handle named without an op, and an export
// carries only ops.
func sameRoots(a, b map[string]any, skip map[string]bool) bool {
	cost := 0
	for name, v := range a {
		w, ok := b[name]
		if !skip[name] && (ok && !sameValue(v, w, &cost) || !ok && !emptyRoot(v)) {
			return false
		}
	}
	for name, w := range b {
		if _, ok := a[name]; !skip[name] && !ok && !emptyRoot(w) {
			return false
		}
	}
	return true
}

// rootsOfTwoKinds lists the names d has roots of different kinds under. The
// JSON has room for one of them, which a document picks by the order it met
// them in, in loro as here, and an import need not meet them in the order the
// edits did (testdata/fuzz/FuzzDocumentImport/fa7644a336364c24), nor at all
// when a change that waits for its deps named one (023e267075fdee95).
func rootsOfTwoKinds(d *Document) map[string]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	kinds := map[string]ContainerKind{}
	two := map[string]bool{}
	note := func(k contKey) {
		if !k.root {
			return
		}
		if kind, ok := kinds[k.name]; ok && kind != k.kind {
			two[k.name] = true
		}
		kinds[k.name] = k.kind
	}
	for k := range d.acquired {
		note(k)
	}
	for k := range d.registered {
		note(k)
	}
	return two
}

func emptyRoot(v any) bool {
	switch x := v.(type) {
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return v == "" || v == int64(0) || v == 0.0
}

// lamportsTie reports whether a blob holds a change that starts at or below
// the last lamport of the change of its peer before it. A hostile history
// can make one, with changes that do not depend on the op before them of
// their own peer; the import that reads it back sorts its changes by
// lamport with Rust's unstable sort, which can put the later one first and
// then refuses it as skipping counters. loro-crdt refuses its own export of
// such a history the same way (testdata/fuzz/FuzzDocumentImport/efd0bbfe5db39d04).
func lamportsTie(blob []byte) bool {
	u, err := DecodeUpdates(blob)
	if err != nil {
		return false
	}
	last := map[uint64]int64{}
	for _, c := range u.Changes {
		if end, ok := last[c.ID.Peer]; ok && c.Lamport < end {
			return true
		}
		last[c.ID.Peer] = c.Lamport + changeEnd(c) - c.ID.Counter
	}
	return false
}

// lamportsForged reports whether a blob holds a change whose lamport is not
// one past the highest it depends on. A change that waited for its deps
// keeps the lamport its author declared, in loro as here, but the import
// that reads the document's export back computes it from the deps. A
// MovableList element is named by its insert's lamport, so a move or a set
// of one that moved to another lamport names nothing there, and loro-crdt
// refuses its own export of such a history too.
func lamportsForged(blob []byte) bool {
	u, err := DecodeUpdates(blob)
	if err != nil {
		return false
	}
	byPeer := map[uint64][]Change{}
	for _, c := range u.Changes {
		byPeer[c.ID.Peer] = append(byPeer[c.ID.Peer], c)
	}
	for _, c := range u.Changes {
		lam := int64(0)
		for _, dep := range c.Deps {
			for _, on := range byPeer[dep.Peer] {
				if on.ID.Counter <= dep.Counter && dep.Counter < changeEnd(on) {
					lam = max(lam, on.Lamport+dep.Counter-on.ID.Counter+1)
				}
			}
		}
		if c.Lamport != lam {
			return true
		}
	}
	return false
}

// fuzzStructures edits the MovableList, Tree and Map roots of an imported
// document through every structure method, and through the containers they
// hold, deleted ones included; errors are fine, panics are not.
func fuzzStructures(t *testing.T, d *Document) {
	ml := d.MovableList("ml")
	_ = ml.Insert(ml.Len(), int64(3))
	if n := ml.Len(); n > 1 {
		_ = ml.Move(0, n-1)
		_ = ml.Set(n/2, "s")
		_ = ml.Delete(0, 1)
	}
	_, _ = ml.InsertContainer(0, KindText)
	_, _ = ml.SetContainer(0, KindCounter)
	for i := range ml.Len() {
		_, _ = ml.Get(i)
		if c, ok := ml.GetContainer(i); ok {
			fuzzEdit(c)
		}
	}
	tr := d.Tree("tr")
	top, _ := tr.Children(TreeRoot)
	n, _ := tr.Create(TreeRoot)
	_, _ = tr.CreateAt(TreeRoot, 0)
	_, _ = tr.CreateAt(n, 0)
	for i, id := range top {
		_ = tr.Move(id, n, 0)
		_ = tr.Move(n, id, 0)
		_ = tr.Move(id, TreeRoot, i)
		_, _ = tr.Parent(id)
		if m, err := tr.Meta(id); err == nil {
			_ = m.Set("k", int64(i))
		}
		if i%2 == 1 {
			_ = tr.Delete(id)
		}
	}
	m := d.Map("m")
	for _, k := range []string{"a", "b", "c", "k"} {
		if c, ok := m.GetContainer(k); ok {
			fuzzEdit(c)
		}
		_, _ = m.EnsureMergeable(k, KindText)
	}
	c, err := m.SetContainer("a", KindTree)
	if err == nil {
		fuzzEdit(c)
		_ = m.Delete("a")
		fuzzEdit(c)
		if !c.IsDeleted() {
			t.Fatalf("container %s is not deleted after its key is", c.ID())
		}
	}
	if _, err := d.JSON(); err != nil {
		t.Fatalf("JSON after structure edits: %v", err)
	}
}

// fuzzHandlesAgree holds what the root handles read, from the indexes their
// edits keep, to the document's JSON, which is merged from the ops: the plain
// items of the MovableList and every node of the tree. It leaves out the roots
// to skip, where the JSON may show another kind.
func fuzzHandlesAgree(t *testing.T, d *Document, state map[string]any, skip map[string]bool) {
	if list, ok := state["ml"].([]any); ok && !skip["ml"] {
		ml, cost := d.MovableList("ml"), 0
		if ml.Len() != len(list) {
			t.Fatalf("MovableList has %d elements, its JSON %d", ml.Len(), len(list))
		}
		for i, want := range list {
			got, err := ml.Get(i)
			id, _ := got.(string) // a container is given by its id
			if err != nil || !sameValue(got, want, &cost) && !strings.HasPrefix(id, "cid:") {
				t.Fatalf("MovableList has %v at %d (%v), its JSON %v", got, i, err, want)
			}
		}
	}
	nodes, ok := state["tr"].([]any)
	if !ok || skip["tr"] {
		return
	}
	tr := d.Tree("tr")
	var level func(parent TreeID, nodes []any)
	level = func(parent TreeID, nodes []any) {
		ids, err := tr.Children(parent)
		if err != nil {
			t.Fatalf("children of %s: %v", parent, err)
		}
		if len(ids) != len(nodes) {
			t.Fatalf("Tree has %d nodes under %s, its JSON %d", len(ids), parent, len(nodes))
		}
		for i, n := range nodes {
			node := n.(map[string]any)
			if node["id"] != ids[i].String() {
				t.Fatalf("Tree has %s under %s at %d, its JSON %v", ids[i], parent, i, node["id"])
			}
			level(ids[i], node["children"].([]any))
		}
	}
	level(TreeRoot, nodes)
}

// fuzzEdit makes one edit through container c, whatever its kind, and
// reads it back.
func fuzzEdit(c Container) {
	switch h := c.(type) {
	case *Text:
		_ = h.Insert(0, "f")
	case *Map:
		_ = h.Set("f", int64(1))
	case *List:
		_ = h.Insert(0, int64(1))
	case *MovableList:
		_ = h.Insert(0, int64(1))
		_ = h.Move(0, h.Len()-1)
	case *Tree:
		_, _ = h.Create(TreeRoot)
	case *Counter:
		_ = h.Increment(1)
	}
	_, _ = c.JSON()
	_ = c.IsDeleted()
}
