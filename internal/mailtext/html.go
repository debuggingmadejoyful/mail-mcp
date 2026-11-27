package mailtext

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

var (
	blockTags = map[string]bool{
		"p": true, "div": true, "br": true, "tr": true, "li": true, "table": true, "ul": true, "ol": true,
		"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "blockquote": true, "hr": true, "pre": true,
		"section": true, "article": true, "header": true, "footer": true,
	}
	hiddenTags  = map[string]bool{"script": true, "style": true, "head": true, "title": true, "noscript": true, "template": true}
	spaceRuns   = regexp.MustCompile(`[ \t\x{00a0}\x{200b}\x{200c}\x{feff}]+`)
	blankLines  = regexp.MustCompile(`\n{3,}`)
	lineEndings = regexp.MustCompile(` *\n *`)
)

func FromHTML(source string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(source))
	var out strings.Builder
	hidden := 0
	var links []string
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return Tidy(out.String())
		case html.TextToken:
			if hidden == 0 {
				out.WriteString(strings.ReplaceAll(string(tokenizer.Text()), "\n", " "))
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			token := tokenizer.Token()
			name := token.Data
			if hiddenTags[name] && token.Type == html.StartTagToken {
				hidden++
			}
			if blockTags[name] {
				out.WriteString("\n")
			}
			if name == "td" || name == "th" {
				out.WriteString(" ")
			}
			if name == "a" && token.Type == html.StartTagToken {
				links = append(links, attribute(token, "href"))
			}
		case html.EndTagToken:
			token := tokenizer.Token()
			name := token.Data
			if hiddenTags[name] && hidden > 0 {
				hidden--
			}
			if name == "a" && len(links) > 0 {
				href := links[len(links)-1]
				links = links[:len(links)-1]
				if hidden == 0 && worthShowing(href, out.String()) {
					out.WriteString(" <" + href + ">")
				}
			}
			if blockTags[name] {
				out.WriteString("\n")
			}
		}
	}
}

func attribute(token html.Token, key string) string {
	for _, a := range token.Attr {
		if a.Key == key {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

func worthShowing(href, written string) bool {
	if !strings.HasPrefix(href, "http://") && !strings.HasPrefix(href, "https://") {
		return false
	}
	return !strings.HasSuffix(strings.TrimSpace(written), href)
}

func Tidy(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = spaceRuns.ReplaceAllString(text, " ")
	text = lineEndings.ReplaceAllString(text, "\n")
	text = blankLines.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}
