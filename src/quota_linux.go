package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type quotaWindow struct {
	Used    *int  `json:"used_percent"`
	Seconds int   `json:"limit_window_seconds"`
	Reset   int64 `json:"reset_at"`
}

type codexQuota struct {
	short, weekly quotaWindow
	problem       string
}

// Only the serial control worker reads the shared Pi account's limits.
type quotaCache struct {
	value codexQuota
	next  time.Time
}

func (c *quotaCache) snapshot() codexQuota {
	if time.Now().Before(c.next) {
		return c.value
	}
	q := readQuota()
	c.value = q
	now := time.Now()
	c.next = now.Add(time.Minute)
	if q.problem != "" {
		c.next = now.Add(10 * time.Second)
	}
	for _, w := range []quotaWindow{q.short, q.weekly} {
		if reset := time.Unix(w.Reset, 0); reset.After(now) && reset.Before(c.next) {
			c.next = reset
		}
	}
	return q
}

func readQuota() codexQuota {
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if dir == "" {
		dir = filepath.Join(os.Getenv("HOME"), ".pi", "agent")
	}
	var auth struct {
		Codex struct{ Access, AccountID string } `json:"openai-codex"`
	}
	if load(filepath.Join(dir, "auth.json"), &auth) != nil || auth.Codex.Access == "" {
		return codexQuota{problem: "Sign in to OpenAI Codex in Pi to see usage."}
	}
	// Pi owns token refresh. Never forward credentials to a redirect target.
	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	req.Header.Set("Authorization", "Bearer "+auth.Codex.Access)
	if auth.Codex.AccountID != "" {
		req.Header.Set("ChatGPT-Account-Id", auth.Codex.AccountID)
	}
	client := http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	unavailable := codexQuota{problem: "Couldn’t check limits. Try /usage again shortly."}
	resp, err := client.Do(req)
	if err != nil {
		return unavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return codexQuota{problem: "Pi’s Codex login needs refreshing. Send a prompt to Pi, then retry /usage."}
	}
	var data struct {
		Limits struct {
			Primary   quotaWindow `json:"primary_window"`
			Secondary quotaWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&data) != nil {
		return unavailable
	}
	var q codexQuota
	for _, w := range []quotaWindow{data.Limits.Primary, data.Limits.Secondary} {
		if w.Used == nil || *w.Used < 0 || *w.Used > 100 || w.Reset <= time.Now().Unix() {
			continue
		}
		switch w.Seconds {
		case 5 * 3600:
			q.short = w
		case 7 * 24 * 3600:
			q.weekly = w
		}
	}
	if q.short.Used == nil && q.weekly.Used == nil {
		return codexQuota{problem: "Codex didn’t report a 5-hour or weekly limit for this account."}
	}
	return q
}

func (q codexQuota) notice() string {
	const title = "<b>Codex usage</b>"
	if q.problem != "" {
		return title + "\n" + q.problem
	}
	return title + q.short.row("5 hours") + q.weekly.row("Weekly")
}

func (w quotaWindow) row(name string) string {
	if w.Used == nil {
		return ""
	}
	left := 100 - *w.Used
	filled := (left + 5) / 10
	bar := "<code>" + strings.Repeat("▰", filled) + strings.Repeat("▱", 10-filled) + "</code>"
	return fmt.Sprintf("\n\n<b>%s</b> · %s%d%% left\n%s · Resets in %s", name, warning(*w.Used, 80, 90), left, bar, w.resetIn())
}

func (w quotaWindow) resetIn() string {
	minutes := max(1, (w.Reset-time.Now().Unix()+59)/60)
	reset := fmt.Sprintf("%dm", minutes)
	if minutes >= 1440 {
		hours := (minutes + 59) / 60
		reset = fmt.Sprintf("%dd %dh", hours/24, hours%24)
	} else if minutes >= 60 {
		reset = fmt.Sprintf("%dh %dm", minutes/60, minutes%60)
	}
	return reset
}
