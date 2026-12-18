package scraper

import (
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/net/html"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

var (
	multiNewlineRe = regexp.MustCompile(`\n{3,}`)
	inlineSpaceRe  = regexp.MustCompile(`[ \t]+`)
)

// HTMLToMarkdown converts a NEO LMS HTML fragment (lesson section or assessment
// description) into clean Markdown and extracts deduplicated hyperlinks and
// inline image URLs (resolved against baseURL).
func HTMLToMarkdown(rawHTML, baseURL string) (string, []model.Link, []string, error) {
	trimmed := strings.TrimSpace(rawHTML)
	if trimmed == "" {
		return "", nil, nil, nil
	}

	root, err := html.Parse(strings.NewReader("<html><body>" + trimmed + "</body></html>"))
	if err != nil {
		return "", nil, nil, fmt.Errorf("parse html: %w", err)
	}

	var b strings.Builder
	var links []model.Link
	var images []string
	seenLinks := make(map[string]struct{})
	seenImages := make(map[string]struct{})

	var walk func(n *html.Node, listDepth int, orderedIdx *int)
	walk = func(n *html.Node, listDepth int, orderedIdx *int) {
		switch n.Type {
		case html.TextNode:
			txt := inlineSpaceRe.ReplaceAllString(strings.ReplaceAll(n.Data, "\u00a0", " "), " ")
			txt = strings.ReplaceAll(txt, "\r\n", "\n")
			txt = strings.ReplaceAll(txt, "\n", " ")
			b.WriteString(txt)
			return

		case html.ElementNode:
			tag := strings.ToLower(n.Data)
			switch tag {
			case "script", "style", "noscript":
				return
			case "br":
				b.WriteString("\n")
				return
			case "hr":
				b.WriteString("\n\n---\n\n")
				return
			case "h1", "h2", "h3", "h4", "h5", "h6":
				level := int(tag[1] - '0')
				b.WriteString("\n\n" + strings.Repeat("#", level) + " ")
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				b.WriteString("\n\n")
				return
			case "p", "div", "section", "article":
				b.WriteString("\n\n")
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				b.WriteString("\n\n")
				return
			case "blockquote":
				var sub strings.Builder
				prev := b
				b = sub
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				quoted := strings.TrimSpace(b.String())
				b = prev
				if quoted != "" {
					b.WriteString("\n\n")
					for _, line := range strings.Split(quoted, "\n") {
						b.WriteString("> " + strings.TrimSpace(line) + "\n")
					}
					b.WriteString("\n")
				}
				return
			case "strong", "b":
				prev := b
				b = strings.Builder{}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				inner := strings.TrimSpace(b.String())
				b = prev
				if inner != "" {
					b.WriteString("**" + inner + "**")
				}
				return
			case "em", "i":
				prev := b
				b = strings.Builder{}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				inner := strings.TrimSpace(b.String())
				b = prev
				if inner != "" {
					b.WriteString("*" + inner + "*")
				}
				return
			case "code":
				inner := strings.TrimSpace(collectPlainText(n))
				if inner != "" {
					b.WriteString("`" + inner + "`")
				}
				return
			case "pre":
				inner := strings.TrimSpace(collectPlainText(n))
				if inner != "" {
					b.WriteString("\n\n```\n" + inner + "\n```\n\n")
				}
				return
			case "ul":
				b.WriteString("\n")
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth+1, nil)
				}
				b.WriteString("\n")
				return
			case "ol":
				b.WriteString("\n")
				idx := 0
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth+1, &idx)
				}
				b.WriteString("\n")
				return
			case "li":
				indent := strings.Repeat("  ", max(listDepth-1, 0))
				prefix := "- "
				if orderedIdx != nil {
					*orderedIdx++
					prefix = fmt.Sprintf("%d. ", *orderedIdx)
				}
				b.WriteString("\n" + indent + prefix)
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				return
			case "a":
				href := strings.TrimSpace(getAttr(n, "href"))
				text := strings.TrimSpace(inlineSpaceRe.ReplaceAllString(collectPlainText(n), " "))
				resolved := resolveRelativeURL(baseURL, href)
				if resolved != "" && !strings.HasPrefix(strings.ToLower(resolved), "javascript:") {
					if _, dup := seenLinks[resolved]; !dup {
						seenLinks[resolved] = struct{}{}
						links = append(links, model.Link{
							Text: nonEmpty(text, resolved),
							URL:  resolved,
						})
					}
					if text != "" {
						b.WriteString(fmt.Sprintf("[%s](%s)", text, resolved))
					} else {
						b.WriteString(resolved)
					}
					return
				}
				if text != "" {
					b.WriteString(text)
				}
				return
			case "img":
				src := strings.TrimSpace(getAttr(n, "src"))
				if src != "" && !strings.HasPrefix(strings.ToLower(src), "data:") {
					resolved := resolveRelativeURL(baseURL, src)
					if resolved != "" {
						if _, dup := seenImages[resolved]; !dup {
							seenImages[resolved] = struct{}{}
							images = append(images, resolved)
						}
					}
				}
				return
			}
		}

		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, listDepth, orderedIdx)
		}
	}

	walk(root, 0, nil)

	lines := strings.Split(b.String(), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
		if !strings.HasPrefix(lines[i], "  ") && !strings.HasPrefix(lines[i], "\t") {
			lines[i] = strings.TrimLeft(lines[i], " ")
		}
	}
	cleaned := strings.TrimSpace(multiNewlineRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
	return cleaned, links, images, nil
}

func collectPlainText(n *html.Node) string {
	if n.Type == html.TextNode {
		return strings.ReplaceAll(n.Data, "\u00a0", " ")
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(collectPlainText(c))
	}
	return b.String()
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}
