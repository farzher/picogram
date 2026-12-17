package main

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func settingsKeys(model, thinking string) keyboard {
	if model == "" || model == "unknown" {
		model = "Choose model"
	} else if thinking != "" {
		model += " · " + thinking
	}
	return keyboard{}.add(model, "m:")
}

type modelOption struct {
	Provider, ID, Name string
}

var modelVersion = regexp.MustCompile(`\b([0-9]+)\.([0-9]+)(?:\.([0-9]+))?\b`)
var modelFamily = regexp.MustCompile(`(?i)\b(sol|astra)\b`)

func (m modelOption) family() string {
	if family := modelFamily.FindString(m.ID + " " + m.Name); family != "" {
		return strings.ToLower(family)
	}
	switch m.ID {
	case "gpt-6.2":
		return "sol"
	case "gpt-6.3":
		return "astra"
	}
	return ""
}

func (m modelOption) version() [3]int {
	var v [3]int
	if parts := modelVersion.FindStringSubmatch(m.ID + " " + m.Name); parts != nil {
		for i, part := range parts[1:] {
			v[i], _ = strconv.Atoi(part)
		}
	}
	return v
}

func latestModels(models []modelOption, provider string) []modelOption {
	latest := make(map[string]modelOption)
	for _, m := range models {
		family := m.family()
		if family == "" {
			continue
		}
		old, ok := latest[family]
		a, b := m.version(), old.version()
		if !ok || slices.Compare(a[:], b[:]) > 0 || (a == b && m.Provider == provider && old.Provider != provider) {
			latest[family] = m
		}
	}
	var options []modelOption
	for _, family := range []string{"sol", "astra"} {
		if m, ok := latest[family]; ok {
			options = append(options, m)
		}
	}
	return options
}

func (p *rpc) models(provider string, out func(string) error) ([]modelOption, error) {
	var d struct{ Models []modelOption }
	if e := p.query("get_available_models", &d, out); e != nil {
		return nil, e
	}
	return latestModels(d.Models, provider), nil
}

// Start with Pi's thinking level and prefer Sol when available.
func (p *rpc) initPrefs(v *prefs, persist func() error, out func(string) error) error {
	if v.Model != "" {
		return nil
	}
	s, e := p.state(out)
	if e != nil {
		return e
	}
	options, e := p.models(s.Model.Provider, out)
	if e != nil {
		return e
	}
	if len(options) > 0 && options[0].family() == "sol" {
		s.Model = model{options[0].Provider, options[0].ID}
	}
	if s.Model.ID == "" || s.Model.ID == "unknown" {
		return nil
	}
	v.Provider, v.Model, v.Thinking = s.Model.Provider, s.Model.ID, s.ThinkingLevel
	return persist()
}

func (p *rpc) prepare(v *prefs, persist func() error, out func(string) error) error {
	if e := p.initPrefs(v, persist, out); e != nil {
		return e
	}
	return p.apply(*v, out)
}

func modelMenu(options []modelOption, levels []string, s piState) result {
	var keys keyboard
	for _, m := range options {
		label := m.Name
		if label == "" {
			label = m.ID
		}
		label += " · " + m.Provider
		if m.Provider == s.Model.Provider && m.ID == s.Model.ID {
			label = "✓ " + label
		}
		keys = keys.add(label, "m:"+m.family())
	}
	for i, level := range levels {
		label := level
		if level == s.ThinkingLevel {
			label = "✓ " + label
		}
		if i%3 == 0 {
			keys = append(keys, []button{})
		}
		keys[len(keys)-1] = append(keys[len(keys)-1], button{label, "t:" + level})
	}
	notice := "Model & thinking"
	if len(options) == 0 {
		notice = "No Sol or Astra models available. Check Pi’s provider configuration."
	}
	return result{Notice: notice, HTML: true, Keyboard: keys, RegularText: true}
}
