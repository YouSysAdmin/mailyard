// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package session

import (
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
	smodel "github.com/yousysadmin/mailyard/internal/models/session"
	usermodel "github.com/yousysadmin/mailyard/internal/models/user"
)

// A session opened while a credential change is still uncommitted waits
// for it and is refused, rather than judged on the row as it was.
func TestOpenWaitsForACredentialChangeInFlight(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Migrate(t, db)
	s, peer := NewStore(db), NewStore(dbtest.Peer(t))
	ctx := t.Context()

	u := &usermodel.User{ID: ids.New(), PasswordHash: "old"}
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id, email, password_hash) VALUES ($1, 'a@x.test', 'old')`, u.ID); err != nil {
		t.Fatal(err)
	}

	open := func(st *Store) (bool, error) {
		return st.Open(ctx, &smodel.Session{ID: ids.New(), UserID: u.ID, ExpiresAt: time.Now().Add(time.Hour)}, u)
	}

	if opened, err := open(s); err != nil || !opened {
		t.Fatalf("with nothing in flight: %v, %v", opened, err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = 'new' WHERE id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		opened bool
		err    error
	}
	got := make(chan answer, 1)
	go func() {
		opened, err := open(peer)
		got <- answer{opened, err}
	}()

	select {
	case a := <-got:
		t.Fatalf("answered before the change committed: %v, %v", a.opened, a.err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if a := <-got; a.err != nil || a.opened {
		t.Errorf("after the change: opened %v, %v, want refused", a.opened, a.err)
	}
}
