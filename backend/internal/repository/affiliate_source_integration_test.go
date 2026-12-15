//go:build integration

package repository

import (
	"context"
	"fmt"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
	"time"
)

func TestAffiliateSource_ReversalAndStatistics(t *testing.T) {
	for _, kind := range []string{"redeem_code", "admin_adjustment"} {
		for _, state := range []string{"frozen", "matured", "available", "transferred"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				tx := testEntTx(t)
				ctx := dbent.NewTxContext(context.Background(), tx)
				c := tx.Client()
				repo := NewAffiliateRepository(c, integrationDB).(*affiliateRepository)
				makeUser := func() *service.User {
					return mustCreateUser(t, c, &service.User{Email: fmt.Sprintf("source-%d@example.com", time.Now().UnixNano()), PasswordHash: "hash", Role: service.RoleUser, Status: service.StatusActive, Balance: 100, Concurrency: 1})
				}
				owner, inviter := makeUser(), makeUser()
				_, err := repo.EnsureUserAffiliate(ctx, inviter.ID)
				require.NoError(t, err)
				codeType := "balance"
				if kind == "admin_adjustment" {
					codeType = "admin_balance"
				}
				rc := &service.RedeemCode{Code: fmt.Sprintf("SRC%d", time.Now().UnixNano()), Type: codeType, Value: 100, Status: "used", UsedBy: &owner.ID}
				require.NoError(t, NewRedeemCodeRepository(c).Create(ctx, rc))
				source := service.AffiliateSource{Type: kind, ID: rc.ID}
				sourceCtx := service.ContextWithAffiliateSource(ctx, source)
				freeze := 0
				if state == "frozen" || state == "matured" {
					freeze = 24
				}
				ok, err := repo.AccrueQuota(sourceCtx, inviter.ID, owner.ID, 20, freeze, nil, 0)
				require.NoError(t, err)
				require.Equal(t, 20.0, ok)
				ok, err = repo.AccrueQuota(sourceCtx, inviter.ID, owner.ID, 20, freeze, nil, 0)
				require.NoError(t, err)
				require.Zero(t, ok)
				if state == "matured" {
					_, err = c.ExecContext(ctx, `UPDATE user_affiliate_ledger SET frozen_until=NOW()-INTERVAL '1 hour' WHERE user_id=$1`, inviter.ID)
					require.NoError(t, err)
				}
				if state == "transferred" {
					_, _, err = repo.TransferQuotaToBalance(ctx, inviter.ID)
					require.NoError(t, err)
				}
				require.Zero(t, querySingleFloat(t, ctx, c, `SELECT total_recharged FROM users WHERE id=$1`, inviter.ID))
				_, _, err = repo.RevokeCreditSource(ctx, source)
				require.NoError(t, err)
				_, _, err = repo.RevokeCreditSource(ctx, source)
				require.NoError(t, err)
				require.Zero(t, querySingleFloat(t, ctx, c, `SELECT balance FROM users WHERE id=$1`, owner.ID))
				require.Zero(t, querySingleFloat(t, ctx, c, `SELECT aff_frozen_quota FROM user_affiliates WHERE user_id=$1`, inviter.ID))
				expected := 0.0
				if state == "transferred" {
					expected = -20
				}
				require.Equal(t, expected, querySingleFloat(t, ctx, c, `SELECT aff_quota FROM user_affiliates WHERE user_id=$1`, inviter.ID))

			})
		}
	}
}

func TestAffiliateSource_ConcurrentReplayAndFailedReversal(t *testing.T) {
	ctx := context.Background()
	c := testEntClient(t)
	owner := mustCreateCommittedAffiliateWithdrawUser(t, "source-owner", 0, 0, 0)
	inviter := mustCreateCommittedAffiliateWithdrawUser(t, "source-inviter", 0, 0, 0)
	repo := NewAffiliateRepository(c, integrationDB).(*affiliateRepository)
	rc := &service.RedeemCode{Code: fmt.Sprintf("R%d", time.Now().UnixNano()), Type: "balance", Value: 10, Status: "used", UsedBy: &owner.ID}
	require.NoError(t, NewRedeemCodeRepository(c).Create(ctx, rc))
	source := service.AffiliateSource{Type: "redeem_code", ID: rc.ID}
	sourceCtx := service.ContextWithAffiliateSource(ctx, source)
	var wg sync.WaitGroup
	outcomes := make(chan float64, 2)
	errors := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := repo.AccrueQuota(sourceCtx, inviter.ID, owner.ID, 2, 0, nil, 0)
			outcomes <- ok
			errors <- err
		}()
	}
	wg.Wait()
	a, b := <-outcomes, <-outcomes
	require.ElementsMatch(t, []float64{2, 0}, []float64{a, b})
	require.NoError(t, <-errors)
	require.NoError(t, <-errors)
	_, _, err := repo.RevokeCreditSource(ctx, source)
	require.ErrorIs(t, err, service.ErrBalanceNegative)
	require.Equal(t, 2.0, querySingleFloat(t, ctx, c, `SELECT aff_quota FROM user_affiliates WHERE user_id=$1`, inviter.ID))
	require.Equal(t, 1, querySingleInt(t, ctx, c, `SELECT COUNT(*) FROM affiliate_credit_sources WHERE source_type=$1 AND source_id=$2 AND state='active'`, source.Type, source.ID))
	userRepo := NewUserRepository(c, integrationDB)
	require.NoError(t, userRepo.UpdateBalance(ctx, owner.ID, 10))
	require.Zero(t, querySingleFloat(t, ctx, c, `SELECT total_recharged FROM users WHERE id=$1`, owner.ID))
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, err := repo.RevokeCreditSource(ctx, source); errors <- err }()
	}
	wg.Wait()
	require.NoError(t, <-errors)
	require.NoError(t, <-errors)
	require.Equal(t, 5.5, querySingleFloat(t, ctx, c, `SELECT balance FROM users WHERE id=$1`, owner.ID))
	require.Zero(t, querySingleFloat(t, ctx, c, `SELECT aff_quota FROM user_affiliates WHERE user_id=$1`, inviter.ID))
}

func TestAffiliateSource_AdminTransactionAndIdempotency(t *testing.T) {
	ctx := context.Background()
	c := testEntClient(t)
	owner := mustCreateCommittedAffiliateWithdrawUser(t, "admin-source", 0, 0, 0)
	userRepo := NewUserRepository(c, integrationDB)
	svc := service.NewAdminService(nil, userRepo, nil, nil, nil, nil, NewRedeemCodeRepository(c), nil, nil, nil, nil, nil, nil, c, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	opCtx := service.ContextWithAdminBalanceOperation(ctx, fmt.Sprintf("op-%d", time.Now().UnixNano()), owner.ID)
	_, err := svc.UpdateUserBalance(opCtx, owner.ID, 10, "add", "source test")
	require.NoError(t, err)
	_, err = svc.UpdateUserBalance(opCtx, owner.ID, 10, "add", "source test")
	require.NoError(t, err)
	require.Equal(t, 15.5, querySingleFloat(t, ctx, c, `SELECT balance FROM users WHERE id=$1`, owner.ID))
	require.Zero(t, querySingleFloat(t, ctx, c, `SELECT total_recharged FROM users WHERE id=$1`, owner.ID))
	require.Equal(t, 1, querySingleInt(t, ctx, c, `SELECT count(*) FROM affiliate_credit_sources WHERE user_id=$1 AND actor_id=$1`, owner.ID))
	_, err = svc.UpdateUserBalance(opCtx, owner.ID, 11, "add", "source test")
	require.ErrorIs(t, err, service.ErrIdempotencyKeyConflict)
	// Force record creation failure AFTER the balance update; the entire transaction must roll back.
	broken := service.NewAdminService(nil, userRepo, nil, nil, nil, nil, &failingSourceRedeemRepo{RedeemCodeRepository: NewRedeemCodeRepository(c)}, nil, nil, nil, nil, nil, nil, c, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	_, err = broken.UpdateUserBalance(ctx, owner.ID, 3, "add", "fail")
	require.ErrorContains(t, err, "source record failure")
	require.Equal(t, 15.5, querySingleFloat(t, ctx, c, `SELECT balance FROM users WHERE id=$1`, owner.ID))
}

type failingSourceRedeemRepo struct{ service.RedeemCodeRepository }

func (*failingSourceRedeemRepo) Create(context.Context, *service.RedeemCode) error {
	return fmt.Errorf("source record failure")
}
