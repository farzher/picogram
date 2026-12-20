package main

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

func relativeAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", d/time.Minute)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", d/time.Hour)
	default:
		return fmt.Sprintf("%dd ago", d/(24*time.Hour))
	}
}

func (u contextUsage) size() (int, string) {
	if u.Tokens != nil {
		return *u.Tokens, ""
	}
	return u.Estimate, "≈"
}

func warning(used, yellow, red int) string {
	switch {
	case used >= red:
		return "🔴 "
	case used >= yellow:
		return "🟡 "
	default:
		return ""
	}
}

func (u contextUsage) suffix() string {
	var label string
	if u.Cost > 0 {
		label = fmt.Sprintf(" · $%.2f", max(0.01, u.Cost))
	}
	if u.Tokens != nil && *u.Tokens == 0 {
		return label + " · 0%"
	}
	tokens, prefix := u.size()
	if tokens <= 0 || u.ContextWindow <= 0 {
		return label
	}
	pct := max(1, int(math.Round(100*float64(tokens)/float64(u.ContextWindow))))
	return label + fmt.Sprintf(" · %s%s%d%%", warning(pct, 30, 40), prefix, pct)
}

func tokenCount(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func compactReply(before int, usage contextUsage) string {
	after, prefix := usage.size()
	if before <= 0 || after <= 0 {
		return "Earlier messages were summarized. Recent messages are unchanged."
	}
	body := fmt.Sprintf("**%s → %s%s tokens**", tokenCount(before), prefix, tokenCount(after))
	if after < before {
		body += fmt.Sprintf("\n\nContext reduced by **%.0f%%**.", 100*float64(before-after)/float64(before))
	}
	return body
}
