package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var sessionPrefix = regexp.MustCompile(`^[0-9a-f-]{8,36}$`)

type prefs struct {
	Session, Provider, Model, Thinking string
}

const settingsTitle = "Settings · "

const helpText = `<b>Sessions</b>
/new — start fresh with an empty context
<i>Tip: Start fresh when switching tasks or when context is around 30% full.</i>

/handoff — continue the same task in a fresh context
/compact — summarize older messages to free up context
/sessions — browse and switch sessions

<b>Settings</b>
/model — choose a model
/thinking — adjust reasoning effort
/update — update Picogram

<b>While Pi works</b>
Send a message to steer the current task.
/q <i>task</i> — queue a separate task
/stop — stop the current task`

func (g *gateway) userDir(id int64) string {
	return filepath.Join(g.path("users"), strconv.FormatInt(id, 10))
}

func command(text string) (string, string) {
	text = strings.TrimSpace(text)
	i := strings.IndexFunc(text, unicode.IsSpace)
	if i < 0 {
		i = len(text)
	}
	name := text[:i]
	if !strings.HasPrefix(name, "/") {
		return "", ""
	}
	name, _, _ = strings.Cut(name, "@")
	return name, strings.TrimSpace(text[i:])
}

func cleanName(arg string) string {
	// Remove line breaks and invisible controls, keep useful Unicode names.
	name := []rune(strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, arg)), " "))
	if len(name) > 36 {
		return strings.TrimSpace(string(name[:35])) + "…"
	}
	return string(name)
}

func newSession(refs string) (string, error) {
	var u [16]byte
	_, _ = rand.Read(u[:])
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", u[:4], u[4:6], u[6:8], u[8:10], u[10:])
	return id, save(filepath.Join(refs, id), sessionRef{Used: time.Now(), Usage: contextUsage{Tokens: new(int)}})
}

type contextUsage struct {
	Tokens        *int
	Estimate      int `json:",omitempty"` // Pi reports no measured usage immediately after compaction.
	ContextWindow int
	Cost          float64
}

type sessionRef struct {
	Name, Preview string
	Used          time.Time
	Usage         contextUsage
	HandoffCost   float64 `json:",omitempty"` // Included in Usage.Cost, but not in Pi's turn stats.
}

func readRef(refs, id string) (sessionRef, error) {
	var ref sessionRef
	if !uuidPattern.MatchString(id) {
		return ref, errors.New("invalid session ID")
	}
	err := load(filepath.Join(refs, id), &ref)
	return ref, err
}

func (r sessionRef) caption() string {
	if r.Name != "" {
		return r.Name
	}
	if r.Preview != "" {
		return r.Preview
	}
	return "New Session"
}

func sessionChoice(refs, arg string) (string, bool, error) {
	arg = strings.ToLower(arg)
	if !sessionPrefix.MatchString(arg) {
		return "", false, nil
	}
	if uuidPattern.MatchString(arg) {
		_, e := readRef(refs, arg)
		if errors.Is(e, os.ErrNotExist) {
			return "", false, nil
		}
		return arg, false, e
	}
	var id string
	ambiguous := false
	e := scanNames(refs, func(n string) {
		if uuidPattern.MatchString(n) && strings.HasPrefix(n, arg) {
			if id != "" {
				ambiguous = true
			}
			id = n
		}
	})
	return id, ambiguous, e
}

type sessionRow struct {
	id string
	sessionRef
}

func (s sessionRow) before(other sessionRow) bool {
	if (s.Name != "") != (other.Name != "") {
		return s.Name != ""
	}
	if s.Used.Equal(other.Used) {
		return s.id < other.id
	}
	return s.Used.After(other.Used)
}

func sessionPicker(refs, selected, after string) (result, error) {
	const pageSize = 8
	keys := keyboard{}.add("＋ New Session", "new")
	title := "None yet"
	if selected != "" {
		title = "Unavailable; select another session or start a new one"
	}
	if after != "" && !uuidPattern.MatchString(after) {
		return result{Notice: "Open /sessions for the session picker."}, nil
	}
	cursor := sessionRow{id: after}
	if after != "" {
		ref, e := readRef(refs, after)
		if e != nil {
			return result{Notice: "That page is no longer available. Open /sessions again."}, nil
		}
		cursor.sessionRef = ref
	}
	skipped := 0
	rows := make([]sessionRow, 0, pageSize+1)
	e := scanNames(refs, func(n string) {
		if !uuidPattern.MatchString(n) {
			return
		}
		ref, e := readRef(refs, n)
		if errors.Is(e, os.ErrNotExist) {
			return
		}
		if e != nil {
			if skipped == 0 {
				log.Printf("session picker: skipping unreadable ref %s (%T)", n[:8], e)
			}
			skipped++
			return
		}
		if n == selected {
			title = ref.caption()
		}
		row := sessionRow{id: n, sessionRef: ref}
		// Hide abandoned new sessions, not conversations with missing usage.
		if n != selected && row.Name == "" && row.Preview == "" && row.Usage.Tokens != nil && *row.Usage.Tokens == 0 {
			return
		}
		if after != "" && !cursor.before(row) {
			return
		}
		i := sort.Search(len(rows), func(i int) bool { return row.before(rows[i]) })
		if i >= pageSize+1 {
			return
		}
		if len(rows) < pageSize+1 {
			rows = append(rows, sessionRow{})
		}
		copy(rows[i+1:], rows[i:])
		rows[i] = row
	})
	if e != nil {
		return result{}, e
	}
	intro := "Current session: " + title
	if skipped > 0 {
		intro += fmt.Sprintf("\nUnreadable sessions skipped: %d", skipped)
	}
	if len(rows) == 0 && after == "" {
		return result{Notice: intro + "\nSend a message to begin, or tap New Session.", Keyboard: keys}, nil
	}
	now := time.Now()
	for _, row := range rows[:min(pageSize, len(rows))] {
		caption := []rune(row.caption())
		if len(caption) > 20 {
			caption = append(caption[:19], '…')
		}
		prefix := ""
		if row.id == selected {
			prefix = "✓ "
		}
		if row.Name != "" {
			prefix += "★ "
		}
		label := prefix + string(caption) + " · " + relativeAge(now.Sub(row.Used)) + row.Usage.suffix()
		keys = keys.add(label, "s:"+row.id)
	}
	if len(rows) > pageSize {
		keys = keys.add("More sessions →", "p:"+rows[pageSize-1].id)
	}
	if after != "" {
		keys = keys.add("↑ First page", "list")
	}
	return result{Notice: intro + "\n★ Named first · Last used · Context used", Keyboard: keys}, nil
}
