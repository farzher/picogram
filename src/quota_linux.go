package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	full          bool
}

var backupID = regexp.MustCompile(`^chatgpt-([1-9][0-9]*)-([a-zA-Z0-9][a-zA-Z0-9_-]{0,31})$`)

type codexLogin struct{ Access, AccountID string }

func agentDir() string {
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if dir == "" {
		dir = filepath.Join(os.Getenv("HOME"), ".pi", "agent")
	}
	return dir
}

func codexAccounts() (map[string]codexLogin, []string) {
	var auth map[string]codexLogin
	if load(filepath.Join(agentDir(), "auth.json"), &auth) != nil {
		return nil, nil
	}
	var backups []string
	for id, login := range auth {
		if login.Access != "" && backupID.MatchString(id) {
			backups = append(backups, id)
		}
	}
	slices.SortFunc(backups, func(a, b string) int {
		x, _, _ := strings.Cut(strings.TrimPrefix(a, "chatgpt-"), "-")
		y, _, _ := strings.Cut(strings.TrimPrefix(b, "chatgpt-"), "-")
		if len(x) != len(y) {
			return len(x) - len(y)
		}
		return strings.Compare(a, b)
	})
	return auth, backups
}

// Keep Pi's provider IDs stable. Each priority slot points to the login used there.
type codexSlot struct{ priority, original, provider string }

func (s codexSlot) label() string {
	label := "Backup " + s.priority
	if s.priority == "0" {
		label = "Primary"
	}
	name := s.provider
	if parts := backupID.FindStringSubmatch(name); parts != nil {
		name = parts[2]
	}
	return label + " · " + name
}

func orderPath() string { return filepath.Join(agentDir(), "picogram-order.json") }

func codexOrder() (map[string]codexLogin, []codexSlot) {
	auth, backups := codexAccounts()
	if auth["openai-codex"].Access == "" {
		return nil, nil
	}
	var order map[string]string
	if len(backups) > 0 && load(orderPath(), &order) != nil {
		order = nil
	}
	var slots []codexSlot
	for _, id := range append([]string{"openai-codex"}, backups...) {
		priority := "0"
		if id != "openai-codex" {
			priority = backupID.FindStringSubmatch(id)[1]
		}
		// Follow the permutation past any login removed since the last swap.
		provider := id
		for next, n := order[id], 0; next != "" && n < len(order); next, n = order[next], n+1 {
			if next == "openai-codex" || (backupID.MatchString(next) && auth[next].Access != "") {
				provider = next
				break
			}
		}
		slots = append(slots, codexSlot{priority, id, provider})
	}
	return auth, slots
}

func codexProviders() string {
	_, slots := codexOrder()
	ids := make([]string, len(slots))
	for i, slot := range slots {
		ids[i] = slot.provider
	}
	return strings.Join(ids, ",")
}

func swapAccounts(a, b string) error {
	_, slots := codexOrder()
	positions := make(map[string]int)
	for i, slot := range slots {
		if _, exists := positions[slot.priority]; exists {
			return fmt.Errorf("duplicate priority %s; check Pi logins", slot.priority)
		}
		positions[slot.priority] = i
	}
	i, okA := positions[a]
	j, okB := positions[b]
	if !okA || !okB || i == j {
		return fmt.Errorf("choose two different signed-in priorities from /usage (0 is primary)")
	}
	slots[i].provider, slots[j].provider = slots[j].provider, slots[i].provider
	order := make(map[string]string)
	for _, slot := range slots {
		if slot.provider != slot.original {
			order[slot.original] = slot.provider
		}
	}
	if err := save(orderPath(), order); err != nil {
		return err
	}
	for _, slot := range slots {
		fmt.Println(slot.label())
	}
	return nil
}

// Only the serial control worker reads the shared Pi accounts' limits.
type quotaCache map[string]*accountCache

func (c *quotaCache) snapshot() string {
	auth, slots := codexOrder()
	notice := "<b>Codex usage</b>"
	if auth["openai-codex"].Access == "" {
		return notice + "\nSign in to OpenAI Codex in Pi to see usage."
	}
	if *c == nil {
		*c = make(quotaCache)
	}
	selected := false
	for _, slot := range slots {
		id := slot.provider
		if (*c)[id] == nil {
			(*c)[id] = &accountCache{}
		}
		q := (*c)[id].snapshot(auth[id])
		if len(slots) > 1 {
			label := slot.label()
			if !selected && !q.full {
				selected = true
				label += " · preferred"
			}
			notice += "\n\n<b>" + label + "</b>"
		}
		if q.problem != "" {
			notice += "\n" + q.problem
		} else {
			notice += q.short.row("5 hours") + q.weekly.row("Weekly")
		}
	}
	return notice
}

type accountCache struct {
	account string
	value   codexQuota
	next    time.Time
}

func (c *accountCache) snapshot(auth codexLogin) codexQuota {
	if c.account == auth.AccountID && time.Now().Before(c.next) {
		return c.value
	}
	q := readQuota(auth)
	c.account = auth.AccountID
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

func readQuota(auth codexLogin) codexQuota {
	// Pi owns token refresh. Never forward credentials to a redirect target.
	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	req.Header.Set("Authorization", "Bearer "+auth.Access)
	if auth.AccountID != "" {
		req.Header.Set("ChatGPT-Account-Id", auth.AccountID)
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
			Full      bool        `json:"limit_reached"`
			Primary   quotaWindow `json:"primary_window"`
			Secondary quotaWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&data) != nil {
		return unavailable
	}
	q := codexQuota{full: data.Limits.Full}
	for _, w := range []quotaWindow{data.Limits.Primary, data.Limits.Secondary} {
		if w.Used == nil || *w.Used < 0 || *w.Used > 100 || w.Reset <= time.Now().Unix() {
			continue
		}
		q.full = q.full || *w.Used == 100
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

func (w quotaWindow) row(name string) string {
	if w.Used == nil {
		return ""
	}
	left := 100 - *w.Used
	filled := (left + 5) / 10
	bar := "<code>" + strings.Repeat("●", filled) + strings.Repeat("○", 10-filled) + "</code>"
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
