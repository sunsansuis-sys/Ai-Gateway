package service

import (
	"context"
	"fmt"
)

// AffiliateSource identifies the durable credit event, never a redeem-code secret.
type AffiliateSource struct {
	Type string
	ID   int64
}
type affiliateSourceKey struct{}

func ContextWithAffiliateSource(ctx context.Context, source AffiliateSource) context.Context {
	return context.WithValue(ctx, affiliateSourceKey{}, source)
}
func AffiliateSourceFromContext(ctx context.Context, orderID *int64) AffiliateSource {
	if orderID != nil {
		return AffiliateSource{Type: "payment_order", ID: *orderID}
	}
	if source, ok := ctx.Value(affiliateSourceKey{}).(AffiliateSource); ok {
		return source
	}
	return AffiliateSource{Type: "legacy_unknown"}
}
func (s AffiliateSource) EventID() string {
	if s.ID <= 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d:accrue", s.Type, s.ID)
}

func (s *AffiliateService) RevokeCreditSource(ctx context.Context, source AffiliateSource) error {
	repo, ok := s.repo.(interface {
		RevokeCreditSource(context.Context, AffiliateSource) (int64, []int64, error)
	})
	if !ok {
		return fmt.Errorf("credit source reversal unavailable")
	}
	userID, inviters, err := repo.RevokeCreditSource(ctx, source)
	if err != nil {
		return err
	}
	s.invalidateAffiliateCaches(ctx, userID)
	for _, id := range inviters {
		s.invalidateAffiliateCaches(ctx, id)
	}
	return nil
}

type adminBalanceOperation struct {
	Key     string
	ActorID int64
}
type adminBalanceOperationKey struct{}

func ContextWithAdminBalanceOperation(ctx context.Context, key string, actorID int64) context.Context {
	return context.WithValue(ctx, adminBalanceOperationKey{}, adminBalanceOperation{Key: key, ActorID: actorID})
}
