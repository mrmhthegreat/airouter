package router

import (
	"context"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// capGate applies a tenant's daily request cap. Generate, Speak and Transcribe
// all call it so the three behave the same.
//
//   - Normal cap: when the cap is used up it returns (false, err) and the
//     request must stop with that *types.TenantLimitError.
//   - Pool-only cap (Tenant.PoolOnlyCap): only shared-pool answers count. When
//     the cap is used up it returns ownOnly=true and capErr set; the caller
//     keeps going but may only use the tenant's own providers (see onlyOwn).
func (r *Router) capGate(ctx context.Context, tenant *types.Tenant, start time.Time) (ownOnly bool, capErr *types.TenantLimitError, err error) {
	if tenant.DailyRequestLimit <= 0 {
		return false, nil, nil
	}
	loc := locFor(tenant.TZ)
	day := tenantDay(tenant, start)
	used, uerr := r.capUsed(ctx, tenant.ID, day, tenant.PoolOnlyCap)
	if uerr != nil || used < tenant.DailyRequestLimit {
		return false, nil, nil //nolint:nilerr // a store that cannot count must not stop every request
	}
	now := start.In(loc)
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, loc)
	capErr = &types.TenantLimitError{RetryAfter: next.Sub(now)}
	if !tenant.PoolOnlyCap {
		return false, capErr, capErr
	}
	return true, capErr, nil
}

// Requests toward the cap are counted per day of the TENANT, in rows of their own.
// The normal usage rows cannot be used for this: they are kept per day of the
// PROVIDER, and the two dates differ for up to a day (a provider that resets at
// Pacific midnight is on yesterday's date for hours after the tenant's midnight).
// Tenant ids start with a letter or digit, so these names cannot clash with one.
const (
	capAllPrefix  = "_cap:"  // every attempt
	capPoolPrefix = "_pool:" // answered by the shared pool
)

func tenantDay(tenant *types.Tenant, t time.Time) string {
	return t.In(locFor(tenant.TZ)).Format("2006-01-02")
}

// capUsed returns how many requests counted toward the cap on a day of the tenant.
func (r *Router) capUsed(ctx context.Context, tenantID, day string, poolOnly bool) (int, error) {
	if poolOnly {
		return r.store.TenantDayUsage(ctx, capPoolPrefix+tenantID, day)
	}
	return r.store.TenantDayUsage(ctx, capAllPrefix+tenantID, day)
}

// bookUsage records one upstream attempt: for the provider's quota and the usage
// report, and toward the tenant's cap. It also runs when the caller has already
// hung up, because the provider was still asked.
func (r *Router) bookUsage(ctx context.Context, tenant *types.Tenant, p types.ProviderConfig, now time.Time, tokens int, failed bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	errs := 0
	if failed {
		errs = 1
	}
	day := tenantDay(tenant, now)
	_ = r.store.AddUsage(ctx, tenant.ID, p.ID, dayOf(p, now), 1, tokens, errs)
	_ = r.store.AddUsage(ctx, capAllPrefix+tenant.ID, 0, day, 1, 0, errs)
	if p.TenantID == "" && !failed {
		_ = r.store.AddUsage(ctx, capPoolPrefix+tenant.ID, 0, day, 1, 0, 0)
	}
}

// onlyOwn keeps only the tenant's own providers.
func onlyOwn(cands []candidate) []candidate {
	var own []candidate
	for _, c := range cands {
		if c.cfg.TenantID != "" {
			own = append(own, c)
		}
	}
	return own
}
