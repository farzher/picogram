package main

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

var summarizeCommands = os.Getenv("PICOGRAM_RAW_COMMANDS") == "0"
var showCommandDetails = os.Getenv("PICOGRAM_COMMAND_DETAILS") == "1"

type toolArgs struct{ path, command, query, site string }

// Tool records may contain a whole file. Match calls using only the bounded
// RPC prefix, never including tool results or output in progress.
func toolEvent(prefix []byte, kind activityKind) activityEvent {
	d := json.NewDecoder(bytes.NewReader(prefix))
	_, _ = d.Token()
	event := activityEvent{kind: kind}
	var name string
	var args toolArgs
fields:
	for d.More() {
		key, err := d.Token()
		if err != nil {
			break
		}
		switch key {
		case "toolCallId":
			_ = d.Decode(&event.callID)
			if kind == toolFinished {
				// Large results may be truncated. Only count explicit successes.
				var end struct {
					IsError *bool `json:"isError"`
				}
				event.success = json.Unmarshal(prefix, &end) == nil && end.IsError != nil && !*end.IsError
				return event
			}
		case "toolName":
			_ = d.Decode(&name)
		case "args":
			args = toolProgressArgs(d)
		default:
			var ignored json.RawMessage
			if d.Decode(&ignored) != nil {
				break fields
			}
		}
	}
	if kind == toolStarted {
		event.step = toolProgressStep(name, args)
		if args.path != "" {
			switch strings.ToLower(name) {
			case "edit", "write":
				event.change = true
				event.path = filepath.Clean(args.path)
			case "read":
				event.path = filepath.Clean(args.path)
			}
		}
	}
	return event
}

func toolProgressArgs(d *json.Decoder) (args toolArgs) {
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return
		}
		var dst *string
		switch key {
		case "path", "file_path":
			dst = &args.path
		case "command":
			dst = &args.command
		case "query", "q", "search_query", "pattern":
			dst = &args.query
		case "url", "uri", "site", "domain":
			dst = &args.site
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return
		}
		if dst != nil {
			_ = json.Unmarshal(value, dst)
		}
	}
	_, _ = d.Token()
	return
}

func toolProgressStep(name string, args toolArgs) activityStep {
	var label string
	switch strings.ToLower(name) {
	case "picogram_image":
		return activityStep{label: "Generating image"}
	case "codemode", "functions.codemode", "web_enable":
		// Hide wrappers and setup; Pi reports the actual work separately.
		return activityStep{}
	case "read":
		label = "Reading"
	case "edit":
		label = "Editing"
	case "write":
		label = "Writing"
	case "grep", "find":
		if pattern := oneLinePreview(args.query); pattern != "" {
			return activityStep{label: "Searching for", code: pattern}
		}
		label = "Searching"
	case "ls":
		label = "Listing"
	case "bash", "powershell":
		command := strings.TrimSpace(args.command)
		if first, rest, ok := strings.Cut(command, "\n"); ok && strings.HasPrefix(first, "# ") {
			// telegramReplyGuide asks Pi for this label independently of code previews.
			label = oneLinePreview(first[2:])
			command = strings.TrimSpace(rest)
		}
		if label == "" {
			label = "Running a shell command"
			if name := commandName(command); name != "" {
				label = "Running " + name
			}
		} else if showCommandDetails && summarizeCommands {
			return activityStep{label: label, code: commandName(command)}
		}
		if showCommandDetails && !summarizeCommands {
			return activityStep{label: label, code: textPreview(command, 240, true), shell: true}
		}
		return activityStep{label: label}
	case "web_search", "search_web", "websearch":
		label = "Searching the web"
		if host := webHost(args.site); host != "" {
			label = "Searching " + host
		}
		if query := oneLinePreview(args.query); query != "" {
			label += " for “" + query + "”"
		}
		return activityStep{label: label}
	case "source_check":
		return activityStep{label: "Checking sources"}
	case "get_search_content":
		return activityStep{label: "Reviewing search results"}
	case "fetch_content", "web_fetch", "fetch_url", "webfetch", "open_url", "browse", "browser":
		if host := webHost(args.site); host != "" {
			return activityStep{label: "Opening " + host}
		}
		return activityStep{label: "Browsing the web"}
	default:
		if name = oneLinePreview(name); name != "" {
			return activityStep{label: "Using", code: name}
		}
		return activityStep{label: "Using a tool"}
	}
	file := oneLinePreview(filepath.Base(args.path))
	if uuidPattern.MatchString(file) {
		file = file[:8] + "…" + file[len(file)-4:]
	}
	if file == "" || file == "." || file == "/" {
		return activityStep{label: label + " files"}
	}
	return activityStep{label: label, code: file}
}

func webHost(site string) string {
	if !strings.Contains(site, "://") {
		site = "https://" + site
	}
	u, err := url.Parse(site)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return oneLinePreview(u.Hostname())
}

func oneLinePreview(text string) string {
	return textPreview(text, 80, false)
}

func textPreview(text string, limit int, multiline bool) string {
	var line strings.Builder
	n, last := 0, 0
	for _, r := range strings.TrimSpace(text) {
		if multiline && r == '\n' {
			// Preserve script lines, but cap their height in the live list.
			if strings.Count(line.String(), "\n") >= 4 {
				return strings.TrimSpace(line.String()) + "…"
			}
		} else if unicode.IsSpace(r) {
			r = ' '
		} else if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if n == limit {
			return strings.TrimSpace(line.String()[:last]) + "…"
		}
		last = line.Len()
		line.WriteRune(r)
		n++
	}
	return strings.TrimSpace(line.String())
}

// Summary mode accepts only a simple first executable token, never arguments.
func commandName(command string) string {
	token := strings.TrimSpace(command)
	if end := strings.IndexFunc(token, unicode.IsSpace); end >= 0 {
		token = token[:end]
	}
	if token == "" || strings.ContainsAny(token, "\"'`$=\\|&;()<>*?{}[]") {
		return ""
	}
	name := filepath.Base(token)
	if len(name) > 32 {
		return ""
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.+", c)) {
			return ""
		}
	}
	return name
}
