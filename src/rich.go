package main

import (
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
)

var richMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)), extension.Strikethrough, extension.TaskList),
	goldmark.WithRendererOptions(html.WithHardWraps(), renderer.WithNodeRenderers(util.Prioritized(richImageAlt{}, 0))),
)

// Rich HTML accepts rows and cells directly inside the table, not HTML's
// section wrappers. Strip Goldmark's raw HTML omission comments as well.
var richTags = strings.NewReplacer(
	"<thead>\n", "", "</thead>\n", "", "<tbody>\n", "", "</tbody>\n", "",
	"<!-- raw HTML omitted -->", "",
)

// Keep only image labels, not image URLs. Unlike normal Telegram HTML, rich
// markup can instruct Telegram to fetch a remote file. Goldmark also keeps raw
// model-supplied HTML disabled, so the model cannot inject those tags directly.
type richImageAlt struct{}

func (richImageAlt) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindImage, func(util.BufWriter, []byte, ast.Node, bool) (ast.WalkStatus, error) {
		return ast.WalkContinue, nil
	})
}

func telegramRichHTML(text string) string {
	var out strings.Builder
	if err := richMarkdown.Convert([]byte(text), &out); err != nil {
		return ""
	}
	return strings.TrimSpace(richTags.Replace(out.String()))
}
