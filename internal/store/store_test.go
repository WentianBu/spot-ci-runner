package store

import (
	"path/filepath"
	"spot-ci-runner/internal/model"
	"testing"
)

func TestExclusiveRecoveryAndIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := Open(path); err == nil {
		other.Close()
		t.Fatal("second writer accepted")
	}
	if err = db.Bind("pool", "repoA"); err != nil {
		t.Fatal(err)
	}
	l := model.Lease{Request: model.Request{Pool: "pool", Token: "token"}, Phase: model.Buying}
	if err = db.Save(l, true); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Bind("pool", "repoB"); err == nil {
		t.Fatal("lease migrated to different repository")
	}
	ls, err := db.Load("pool")
	if err != nil || len(ls) != 1 || ls[0] != l {
		t.Fatal(ls, err)
	}
	l.Phase = model.Retired
	if err = db.Save(l, true); err != nil {
		t.Fatal(err)
	}
	if err = db.Bind("pool", "repoB"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.db.QueryRow("SELECT count(*) FROM history").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
