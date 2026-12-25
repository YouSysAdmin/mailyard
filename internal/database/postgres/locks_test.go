// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package postgres

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/database/dbtest"
)

// Holders of different locks go on to use the pool, so they must not be
// what fills it. As many holders as the pool has connections used to
// leave none for the statement each of them held its lock for, and none
// for anybody else on the node.
func TestLockHoldersLeaveThePoolUsable(t *testing.T) {
	db := dbtest.Open(t)
	dbtest.Schema(t, db, `CREATE TABLE goose_db_version (id INTEGER)`)

	var schema string
	if err := db.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}

	dsn, err := url.Parse(os.Getenv(dbtest.DSNEnv))
	if err != nil {
		t.Fatal(err)
	}

	q := dsn.Query()
	q.Set("search_path", schema)
	dsn.RawQuery = q.Encode()

	for _, conns := range []int{1, 2, 5} {
		t.Run(fmt.Sprintf("%d connections", conns), func(t *testing.T) {
			pg, err := OpenWith(dsn.String(), nil, false, Pool{MaxOpen: conns, MaxIdle: conns})
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = pg.Close() }()

			st := BindStore(pg, &crypto.Service{}, env.ReplicaReadsConfig{})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			// Every one of these is a holder at the same moment.
			for i := range conns {
				release, err := st.Locks.Hold(ctx, "test", fmt.Sprintf("held-%d", i))
				if err != nil {
					t.Fatalf("Hold: %v", err)
				}

				defer release()
			}

			var one int
			if err := pg.DB().QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
				t.Fatalf("no connection left beside %d lock holders: %v", conns, err)
			}
		})
	}

	// Many more holders than either pool has connections, each doing
	// the work it took the lock for.
	pg, err := OpenWith(dsn.String(), nil, false, Pool{MaxOpen: 3})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = pg.Close() }()

	st := BindStore(pg, &crypto.Service{}, env.ReplicaReadsConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			release, err := st.Locks.Hold(ctx, "test", fmt.Sprintf("many-%d", i))
			if err != nil {
				t.Errorf("Hold %d: %v", i, err)

				return
			}

			defer release()

			var one int
			if err := pg.DB().QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
				t.Errorf("holder %d got no connection for its work: %v", i, err)
			}
		})
	}

	wg.Wait()
}
