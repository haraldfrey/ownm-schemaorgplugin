package main

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// noiseTags are dropped entirely (tag and text content alike) before a
// page is hashed or sent to the AI worker. Ported from
// udg_ai_structureddata - a comparable TYPO3 extension that generates
// the same kind of JSON-LD - after noticing our crawler was hashing raw
// HTML: tracking scripts, cookie banners and other noise in these tags
// would otherwise flip the hash on every crawl even when the page's
// actual content never changed, defeating hash-based skip detection.
var noiseTags = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Nav: true, atom.Footer: true,
	atom.Head: true, atom.Aside: true, atom.Noscript: true, atom.Iframe: true,
	atom.Svg: true, atom.Form: true, atom.Button: true, atom.Input: true,
	atom.Select: true, atom.Textarea: true,
}

// cleanPageText strips noiseTags from body and returns the remaining
// visible text, whitespace-collapsed - the basis for both the
// change-detection hash and the AI prompt (see crawlPage), instead of
// hashing/prompting on raw HTML. html.Parse recovers from malformed
// markup the same way a browser does, so this only errors on an I/O
// failure from the io.Reader, never on bad markup.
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
