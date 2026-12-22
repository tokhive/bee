package bee

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
)

// kimiBalancePath is the open platform's documented balance endpoint.
const kimiBalancePath = "/v1/users/me/balance"

// kimiBalance reads a pay-as-you-go account's available balance: its cash and
// vouchers together, which is what Kimi lets a call spend.
func kimiBalance(ctx context.Context, client *http.Client, origin, key string) (*keyUsage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(origin, "/")+kimiBalancePath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New(unanswered(kimiBalancePath, err))
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, errKeyRefused
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered HTTP %d", kimiBalancePath, res.StatusCode)
	}
	var answer struct {
		Data struct {
			Available *float64 `json:"available_balance"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&answer); err != nil {
		return nil, fmt.Errorf("%s not understood", kimiBalancePath)
	}
	amount := answer.Data.Available
	if amount == nil || math.IsNaN(*amount) || math.IsInf(*amount, 0) {
		return nil, errors.New("the account reported no balance")
	}
	return balanceLeft(*amount), nil
}
