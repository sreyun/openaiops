package main

import "testing"

func TestMessageHub(t *testing.T) {
	h := newMessageHub()
	h.push("incident", "critical", "T1", "b1", "sre", "1")
	h.push("ai", "info", "T2", "b2", "sre", "1")
	if got := h.unreadCountFor("alice", nil); got != 2 {
		t.Fatalf("unread = %d, want 2", got)
	}
	list, _ := h.listFor("alice", nil, 10)
	if len(list) != 2 || list[0].Title != "T2" { // newest-first
		t.Fatalf("list order wrong: %+v", list)
	}
	h.markReadFor("alice", []int64{list[0].ID})
	if got := h.unreadCountFor("alice", nil); got != 1 {
		t.Fatalf("unread after markRead = %d, want 1", got)
	}
	h.markAllReadFor("alice", nil)
	if got := h.unreadCountFor("alice", nil); got != 0 {
		t.Fatalf("unread after markAllRead = %d, want 0", got)
	}
	// export/import round-trip preserves messages + read state + continues nextID
	h2 := newMessageHub()
	h2.importMsgs(h.export())
	if h2.unreadCountFor("alice", nil) != 0 || len(h2.list(10)) != 2 {
		t.Fatalf("import round-trip failed")
	}
	h2.push("system", "info", "T3", "", "", "")
	if h2.list(1)[0].ID != 3 { // nextID continued from imported max (2)
		t.Fatalf("nextID not continued after import, got %d", h2.list(1)[0].ID)
	}
}
