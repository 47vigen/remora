package surplus

// Surplus upstream error codes handled specially by remora's cooling.
//
// Verified 2026-12-03 from https://www.surplusintelligence.ai/llms-full.txt:
// param appears only on 400 validation errors, never on 404 or 402, so the front door
// falls back in-request on 404 minimum_discount_not_met (B/core/failureclass.go:194,318-324)
// and remora cools the member for 60 s.
const (
	ErrMinimumDiscountNotMet         = "minimum_discount_not_met"
	ErrMinimumDiscountSupplyCooldown = "minimum_discount_supply_cooldown"
	ErrNoHealthySellers              = "no_healthy_sellers"
	ErrNoHealthyTrustedSellers       = "no_healthy_trusted_sellers"
	ErrInsufficientCredit            = "insufficient_credit"
	ErrBudgetExceeded                = "budget_exceeded"
)
