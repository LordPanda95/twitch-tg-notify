package donatty

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

var (
	amountPattern   = regexp.MustCompile(`^[0-9]{1,18}(\.[0-9]{1,8})?$`)
	currencyPattern = regexp.MustCompile(`^[A-Z]{3,10}$`)
)

type money struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

func (m money) valid() bool {
	return amountPattern.MatchString(m.Value) && currencyPattern.MatchString(m.Currency)
}

// ActiveGoal implements domain.GoalSource.
func (c *Client) ActiveGoal(ctx context.Context, profileID int64) (domain.Goal, error) {
	if !c.Enabled() {
		return domain.Goal{}, fmt.Errorf("get donatty goal: %w", domain.ErrNotFound)
	}
	budget, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()
	goal, err := c.activeGoal(budget, profileID)
	if err == nil {
		return goal, nil
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, domain.ErrTemporary) && !errors.Is(err, domain.ErrReconnectRequired) {
		err = fmt.Errorf("%w: %w", domain.ErrTemporary, err)
	}
	return domain.Goal{}, fmt.Errorf("get donatty goal: %w", err)
}

func (c *Client) activeGoal(ctx context.Context, profileID int64) (domain.Goal, error) {
	access, err := c.accessToken(ctx, profileID, "")
	if err != nil {
		return domain.Goal{}, err
	}
	goal, err := c.fetchGoal(ctx, access)
	if !hasStatus(err, http.StatusUnauthorized, http.StatusForbidden) {
		return goal, err
	}
	if access, err = c.accessToken(ctx, profileID, access); err != nil {
		return domain.Goal{}, err
	}
	goal, err = c.fetchGoal(ctx, access)
	if hasStatus(err, http.StatusUnauthorized, http.StatusForbidden) {
		return domain.Goal{}, c.accessRefused(ctx, profileID, access, err)
	}
	return goal, err
}

// accessRefused handles a refusal of a token that has just been issued.
func (c *Client) accessRefused(ctx context.Context, profileID int64, access string, cause error) error {
	unlock, err := c.lock(ctx, profileID)
	if err != nil {
		return err
	}
	defer unlock()
	conn, err := c.opts.Store.DonattyConnection(ctx, profileID)
	if err != nil {
		return err
	}
	if conn.Tokens.Access != access {
		// The streamer signed in again or the token was refreshed meanwhile.
		return fmt.Errorf("%w: %w", domain.ErrTemporary, cause)
	}
	return c.connectionLost(ctx, profileID, cause)
}

func (c *Client) fetchGoal(ctx context.Context, access string) (domain.Goal, error) {
	var page struct {
		Items []struct {
			Raised money `json:"raised"`
			Target money `json:"target"`
		} `json:"items"`
	}
	err := c.getJSON(ctx, "/v1/goals?status=ACTIVE&limit=1", access, 0, &page)
	var refused *statusError
	switch {
	case errors.Is(err, errMalformed),
		errors.As(err, &refused) && !errors.Is(err, domain.ErrTemporary) &&
			!hasStatus(err, http.StatusUnauthorized, http.StatusForbidden):
		return domain.Goal{}, fmt.Errorf("%w: %w", domain.ErrTemporary, err)
	case err != nil:
		return domain.Goal{}, err
	case len(page.Items) == 0:
		return domain.Goal{}, domain.ErrNoGoal
	}
	raised, target := page.Items[0].Raised, page.Items[0].Target
	if !raised.valid() || !target.valid() {
		return domain.Goal{}, fmt.Errorf("%w: %w: invalid amount", domain.ErrTemporary, errMalformed)
	}
	return domain.Goal{
		Raised: raised.Value, RaisedCurrency: raised.Currency,
		Target: target.Value, TargetCurrency: target.Currency,
	}, nil
}
