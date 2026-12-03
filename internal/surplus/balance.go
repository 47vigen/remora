package surplus

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Balance is the last checked credit balance of one Surplus provider.
type Balance struct {
	CreditMicroUSD int64
	CheckedAt      time.Time
	Err            string
}

type balanceResponse struct {
	CreditBalanceUSDC json.RawMessage `json:"credit_balance_usdc"`
}

func parseBalance(body []byte) (int64, error) {
	var resp balanceResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, fmt.Errorf("surplus balance: decode: %w", err)
	}
	raw := strings.TrimSpace(string(resp.CreditBalanceUSDC))
	if raw == "" || raw == "null" {
		return 0, errors.New("surplus balance: missing credit_balance_usdc")
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(resp.CreditBalanceUSDC, &s); err != nil {
			return 0, fmt.Errorf("surplus balance: credit_balance_usdc: %w", err)
		}
		raw = strings.TrimSpace(s)
		if raw == "" {
			return 0, errors.New("surplus balance: empty credit_balance_usdc")
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("surplus balance: parse credit_balance_usdc: %w", err)
	}
	return v, nil
}
