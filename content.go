package main

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// noiseTags are dropped before a page is hashed or sent to the AI
// worker - same idea as the TYPO3 extension udg_ai_structureddata.
// Without this, tracking scripts would flip the hash on every crawl.
var noiseTags = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Nav: true, atom.Footer: true,
	atom.Head: true, atom.Aside: true, atom.Noscript: true, atom.Iframe: true,
	atom.Svg: true, atom.Form: true, atom.Button: true, atom.Input: true,
	atom.Select: true, atom.Textarea: true,
}

// cleanPageText strips noiseTags from body and returns the remaining
// visible text - the basis for the change-detection hash and the AI
// prompt, instead of raw HTML. Only errors on an actual I/O failure.
func cleanPageText(body []byte) (string, error) {
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return "", fmt.Errorf("parse html: %w", err)
	}
	var b strings.Builder
	extractVisibleText(doc, &b)
	return strings.Join(strings.Fields(b.String()), " "), nil
}

func extractVisibleText(n *html.Node, b *strings.Builder) {
	if n.Type == html.ElementNode && noiseTags[n.DataAtom] {
		return
	}
	if n.Type == html.TextNode {
		b.WriteString(n.Data)
		b.WriteByte(' ')
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		extractVisibleText(c, b)
	}
}
