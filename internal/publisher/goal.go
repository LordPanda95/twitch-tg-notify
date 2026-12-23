package publisher

import (
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

var (
	amountPattern   = regexp.MustCompile(`^([0-9]{1,18})(?:\.([0-9]{1,18}))?$`)
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
)

// FormatGoal returns the text of the donate button, for example
// "🎯 3 500 / 10 000 ₽ (35%)", or "" if there is nothing to show (FR-37, FR-38).
// Thousands are separated by a no-break space.
func FormatGoal(goal domain.Goal) string {
	raised, raisedUnits, ok := parseAmount(goal.Raised)
	if !ok {
		return ""
	}
	target, targetUnits, ok := parseAmount(goal.Target)
	if !ok || target.Sign() == 0 {
		return ""
	}
	currency := goal.TargetCurrency
	if currency != goal.RaisedCurrency || !currencyPattern.MatchString(currency) {
		return ""
	}
	if currency == "RUB" {
		currency = "₽"
	}
	percent := new(big.Int).Mul(raised, big.NewInt(100))
	percent.Quo(percent, target)
	return fmt.Sprintf("🎯 %s / %s %s (%s%%)", groupThousands(raisedUnits), groupThousands(targetUnits), currency, percent)
}

// parseAmount returns a non-negative amount in units of 10^-18 and its whole part.
func parseAmount(s string) (scaled *big.Int, whole string, ok bool) {
	m := amountPattern.FindStringSubmatch(s)
	if m == nil {
		return nil, "", false
	}
	scaled, ok = new(big.Int).SetString(m[1]+m[2]+strings.Repeat("0", 18-len(m[2])), 10)
	whole = strings.TrimLeft(m[1], "0")
	if whole == "" {
		whole = "0"
	}
	return scaled, whole, ok
}

func groupThousands(digits string) string {
	var b strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteRune('\u00a0')
		}
		b.WriteRune(d)
	}
	return b.String()
}
