package bee

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// A public error retains diagnostic text, never authorization or login material.
// Successful responses are not passed to this function.
func safeResponseBody(raw []byte, secrets ...string) string {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) == nil && decoder.Decode(new(any)) == io.EOF {
		var redact func(any) any
		redact = func(v any) any {
			switch v := v.(type) {
			case map[string]any:
				for key, item := range v {
					name := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
					switch name {
					case "authorization", "proxyauthorization", "cookie", "setcookie", "password", "secret", "credential", "credentials", "token", "accesstoken", "refreshtoken", "idtoken", "apikey", "privatekey", "seed", "mnemonic", "ticket", "email", "clientsecret", "sourcecode", "source", "prompt", "messages", "requestbody", "request", "content":
						v[key] = "[redacted]"
					default:
						v[key] = redact(item)
					}
				}
				return v
			case []any:
				for i := range v {
					v[i] = redact(v[i])
				}
				return v
			case string:
				return safeText(v, secrets...)
			default:
				return v
			}
		}
		safe, _ := json.Marshal(redact(value))
		return boundedFailureText(string(safe), 24000)
	}
	if summary, ok := htmlPageSummary(raw, secrets...); ok {
		return boundedFailureText(summary, 1024)
	}
	return boundedFailureText(safeText(string(raw), secrets...), 24000)
}

// htmlPageSummary reduces an HTML error page, such as a CDN block page or a
// region refusal, to its title and visible text. The markup, styles, scripts
// and inline images say nothing about the failure and fill a log screen.
// The extracted text is redacted before it is cut and quoted, so a secret the
// page echoes is matched whole.
func htmlPageSummary(raw []byte, secrets ...string) (string, bool) {
	if !strings.HasPrefix(http.DetectContentType(raw), "text/html") {
		return "", false
	}
	root, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return "", false
	}
	var title, text []string
	var walk func(*html.Node, bool)
	walk = func(n *html.Node, inTitle bool) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "script", "style", "noscript", "template", "svg", "math", "iframe":
				return
			case "title":
				inTitle = true
			}
		}
		if n.Type == html.TextNode {
			if inTitle {
				title = append(title, strings.Fields(n.Data)...)
			} else {
				text = append(text, strings.Fields(n.Data)...)
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child, inTitle)
		}
	}
	walk(root, false)
	summary := fmt.Sprintf("html page bytes=%d", len(raw))
	if len(title) > 0 {
		summary += " title=" + strconv.Quote(boundedFailureText(safeText(strings.Join(title, " "), secrets...), 200))
	}
	if len(text) > 0 {
		summary += " text=" + strconv.Quote(boundedFailureText(safeText(strings.Join(text, " "), secrets...), 600))
	}
	return summary, true
}

func boundedFailureText(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return '�'
		}
		return r
	}, strings.ToValidUTF8(value, "�"))
	if len(value) <= limit {
		return value
	}
	n := limit
	for n > 0 && !utf8.RuneStart(value[n]) {
		n--
	}
	return fmt.Sprintf("%s [truncated: bytes=%d retained=%d]", value[:n], len(value), n)
}

type safeTransportFailure struct {
	cause   error
	message string
}

func (e *safeTransportFailure) Error() string { return e.message }
func (e *safeTransportFailure) Unwrap() error { return e.cause }
