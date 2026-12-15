//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"testing"
	"time"
)

func TestRefundSnapshotPostgresAcceptance(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:18.1-alpine3.23", tcpostgres.WithDatabase("refund_test"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	defer pg.Terminate(ctx)
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	defer client.Close()
	_, err = db.ExecContext(ctx, `CREATE TABLE user_subscriptions(id BIGINT PRIMARY KEY,user_id BIGINT,group_id BIGINT,expires_at TIMESTAMPTZ,status TEXT,deleted_at TIMESTAMPTZ,updated_at TIMESTAMPTZ);CREATE UNIQUE INDEX active_subscription ON user_subscriptions(user_id,group_id) WHERE deleted_at IS NULL;CREATE TABLE payment_audit_logs(refund_attempt_id BIGINT,action TEXT,detail TEXT)`)
	require.NoError(t, err)
	for _, mode := range []string{"restore_expired", "renewal_conflict", "replacement_conflict"} {
		t.Run(mode, func(t *testing.T) {
			_, err := db.ExecContext(ctx, "TRUNCATE user_subscriptions,payment_audit_logs")
			require.NoError(t, err)
			expiry := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
			deleted := expiry.Add(time.Hour)
			snapshot := refundSubscriptionSnapshot{Before: refundSubscriptionState{Expires: expiry, Status: "active"}, After: refundSubscriptionState{Expires: expiry, Status: "active", Deleted: &deleted}}
			raw, err := json.Marshal(snapshot)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "INSERT INTO user_subscriptions(id,user_id,group_id,expires_at,status,deleted_at) VALUES(1,1,1,$1,'active',$2)", expiry, deleted)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "INSERT INTO payment_audit_logs VALUES(1,'SUBSCRIPTION_REFUND_SNAPSHOT',$1)", string(raw))
			require.NoError(t, err)
			if mode == "renewal_conflict" {
				_, err = db.ExecContext(ctx, "UPDATE user_subscriptions SET expires_at=expires_at+interval '3 days' WHERE id=1")
				require.NoError(t, err)
			}
			if mode == "replacement_conflict" {
				_, err = db.ExecContext(ctx, "INSERT INTO user_subscriptions(id,user_id,group_id,expires_at,status) VALUES(2,1,1,$1,'active')", expiry.Add(72*time.Hour))
				require.NoError(t, err)
			}
			tx, err := client.Tx(ctx)
			require.NoError(t, err)
			err = restoreRefundSubscription(ctx, tx, 1, 1)
			if mode == "restore_expired" {
				require.NoError(t, err)
				require.NoError(t, tx.Commit())
				var got time.Time
				var gone *time.Time
				require.NoError(t, db.QueryRowContext(ctx, "SELECT expires_at,deleted_at FROM user_subscriptions WHERE id=1").Scan(&got, &gone))
				require.True(t, got.Equal(expiry))
				require.Nil(t, gone)
			} else {
				require.Error(t, err)
				require.NoError(t, tx.Rollback())
				var gone *time.Time
				require.NoError(t, db.QueryRowContext(ctx, "SELECT deleted_at FROM user_subscriptions WHERE id=1").Scan(&gone))
				require.NotNil(t, gone)
			}
		})
	}
}
