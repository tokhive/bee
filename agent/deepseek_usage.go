package bee

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
)

// deepseekBalancePath is DeepSeek's documented balance endpoint.
const deepseekBalancePath = "/user/balance"

// deepseekBalance reads what an account can spend: money topped up and granted
// together. An account may hold yuan and dollars at once, and DeepSeek answers
// for both, at zero for the one it does not hold. A currency that holds nothing
// is left out while the other holds something.
func deepseekBalance(ctx context.Context, client *http.Client, origin, key string) (*keyUsage, error) {
	var answer struct {
		Balances []struct {
			Currency string `json:"currency"`
			Total    string `json:"total_balance"`
		} `json:"balance_infos"`
	}
	if err := bearerGet(ctx, client, origin, deepseekBalancePath, key, &answer); err != nil {
		return nil, err
	}
	held := map[string]*keyUsage{}
	for _, balance := range answer.Balances {
		amount, err := strconv.ParseFloat(balance.Total, 64)
		if err != nil || math.IsNaN(amount) || math.IsInf(amount, 0) {
			continue
		}
		held[balance.Currency] = balanceLeft(amount)
	}
	yuan, dollars := held["CNY"], held["USD"]
	switch {
	case dollars == nil && yuan == nil:
		return nil, errors.New("the account reported no balance")
	case dollars == nil || dollars.Balance == "0.00" && yuan != nil:
		return yuan, nil
	case yuan == nil || yuan.Balance == "0.00":
		return &keyUsage{ObservedAt: dollars.ObservedAt, BalanceUSD: dollars.Balance}, nil
	}
	yuan.BalanceUSD = dollars.Balance
	return yuan, nil
}
