package main

import (
	"fmt"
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

func (u contextUsage) suffix() string {
	var label string
	if u.Cost > 0 {
		label = fmt.Sprintf(" · $%.2f", max(0.01, u.Cost))
	}
	if u.Tokens != nil && *u.Tokens == 0 {
		return label + " · 0%"
	}
	if u.Tokens == nil || u.ContextWindow <= 0 {
		return label
	}
	pct := 100 * float64(*u.Tokens) / float64(u.ContextWindow)
	return label + fmt.Sprintf(" · %.0f%%", max(1, pct))
}
