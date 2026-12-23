package publisher

import (
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	// maxCaption is in UTF-16 code units of the visible text.
	maxCaption = 1024
	// maxTemplateBytes and maxVariables bound the size of the HTML that Telegram parses.
	maxTemplateBytes = 8192
	maxVariables     = 50
	maxLinkBytes     = 2048
	// maxLogin is the longest Twitch login.
	maxLogin   = 25
	twitchLink = "https://www.twitch.tv/"
)

const (
	varStream  = "stream"
	varChannel = "channel"
	varTitle   = "title"
	varGame    = "game"
	varURL     = "url"
)

var (
	variablePattern = regexp.MustCompile(`^\{([^{}<>\n]+)\}`)
	entityPattern   = regexp.MustCompile(`^&(#[0-9]{1,7}|#[xX][0-9a-fA-F]{1,6}|[a-zA-Z][a-zA-Z0-9]*);`)
	closePattern    = regexp.MustCompile(`^</([a-zA-Z-]+)\s*>`)
	openPattern     = regexp.MustCompile(`^<([a-zA-Z-]+)((?:\s+[a-zA-Z-]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'<>=]+))?)*)\s*>`)
	attrPattern     = regexp.MustCompile(`([a-zA-Z-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'<>=]+)))?`)
	tagStartPattern = regexp.MustCompile(`^</?[^\s<>]{0,32}`)
	languagePattern = regexp.MustCompile(`^language-[a-zA-Z0-9_+#.-]{1,32}$`)
)

type nodeKind int

const (
	nodeText     nodeKind = iota // value is plain text without line breaks
	nodeNewline                  // a line break
	nodeVariable                 // value is a name
	nodeTag                      // value is ready HTML
	nodeURLTag                   // <a href="{url}">
)

type node struct {
	kind  nodeKind
	value string
}

// ValidateTemplate returns *domain.TemplateError if the template cannot be used.
func (p *Posts) ValidateTemplate(template string) error {
	_, err := parseTemplate(template)
	return err
}

func problem(p domain.TemplateProblem, detail string) error {
	return &domain.TemplateError{Problem: p, Detail: detail}
}

func badMarkup(detail string) error { return problem(domain.TemplateBadMarkup, detail) }

// parser reads a template: Telegram HTML with variables.
//
//   - {name} is a variable, and an unknown name is an error. A brace without a
//     pair and {} are plain text.
//   - & that does not start an entity and a lone > are plain text, < is an error.
//   - Entities and text are decoded here and escaped again on rendering, so the
//     result does not depend on how Telegram treats unusual input.
type parser struct {
	rest      string
	nodes     []node
	open      []string
	text      strings.Builder
	variables int
}

// parseTemplate returns only templates that give a valid caption for any values.
func parseTemplate(template string) ([]node, error) {
	if strings.TrimSpace(template) == "" {
		return nil, problem(domain.TemplateEmpty, "")
	}
	if len(template) > maxTemplateBytes {
		return nil, problem(domain.TemplateTooLong, "")
	}
	if !utf8.ValidString(template) {
		return nil, badMarkup("")
	}
	p := parser{rest: strings.ReplaceAll(template, "\r\n", "\n")}
	for p.rest != "" {
		if err := p.next(); err != nil {
			return nil, err
		}
	}
	p.flush()
	if len(p.open) > 0 {
		return nil, badMarkup("<" + p.open[len(p.open)-1] + ">")
	}
	if p.variables > maxVariables {
		return nil, problem(domain.TemplateTooLong, "")
	}
	if p.blank() {
		return nil, problem(domain.TemplateEmpty, "")
	}
	// The address is never shortened, so it is counted at its longest.
	longest := values{url: twitchLink + strings.Repeat("a", maxLogin)}
	if visibleLen(p.nodes, longest, false) > maxCaption {
		return nil, problem(domain.TemplateTooLong, "")
	}
	return p.nodes, nil
}

func (p *parser) next() error {
	switch p.rest[0] {
	case '<':
		if m := closePattern.FindStringSubmatch(p.rest); m != nil {
			return p.closeTag(m[0], strings.ToLower(m[1]))
		}
		if m := openPattern.FindStringSubmatch(p.rest); m != nil {
			return p.openTag(m[0], strings.ToLower(m[1]), m[2])
		}
		return badMarkup(tagStartPattern.FindString(p.rest))
	case '{':
		if m := variablePattern.FindStringSubmatch(p.rest); m != nil {
			return p.variable(m[0], m[1])
		}
	case '&':
		if m := entityPattern.FindString(p.rest); m != "" {
			text, ok := decodeEntity(m)
			if !ok {
				return badMarkup(m)
			}
			p.addText(text)
			p.rest = p.rest[len(m):]
			return nil
		}
	}
	_, size := utf8.DecodeRuneInString(p.rest)
	p.addText(p.rest[:size])
	p.rest = p.rest[size:]
	return nil
}

func (p *parser) addText(s string) {
	if s == "\n" {
		p.add(nodeNewline, "")
		return
	}
	p.text.WriteString(cleanText(s))
}

func (p *parser) flush() {
	if p.text.Len() > 0 {
		p.nodes = append(p.nodes, node{nodeText, p.text.String()})
		p.text.Reset()
	}
}

func (p *parser) add(kind nodeKind, value string) {
	p.flush()
	p.nodes = append(p.nodes, node{kind, value})
}

func (p *parser) inside(names ...string) bool {
	return slices.ContainsFunc(p.open, func(name string) bool { return slices.Contains(names, name) })
}

func (p *parser) variable(source, name string) error {
	switch name {
	case varStream:
		// It is a link, and links do not nest or work inside code.
		if p.inside("a", "code", "pre") {
			return badMarkup(source)
		}
	case varChannel, varTitle, varGame, varURL:
	default:
		return problem(domain.TemplateUnknownVariable, source)
	}
	p.variables++
	p.add(nodeVariable, name)
	p.rest = p.rest[len(source):]
	return nil
}

func (p *parser) closeTag(source, name string) error {
	if len(p.open) == 0 || p.open[len(p.open)-1] != name {
		return badMarkup("</" + name + ">")
	}
	p.open = p.open[:len(p.open)-1]
	p.add(nodeTag, "</"+name+">")
	p.rest = p.rest[len(source):]
	return nil
}

func (p *parser) openTag(source, name, attributes string) error {
	bad := badMarkup("<" + name + ">")
	attrs := map[string]string{}
	for _, m := range attrPattern.FindAllStringSubmatch(attributes, -1) {
		key := strings.ToLower(m[1])
		if _, repeated := attrs[key]; repeated {
			return bad
		}
		attrs[key] = m[2] + m[3] + m[4]
	}
	// only returns the value of the single allowed attribute.
	only := func(key string) (string, bool) {
		value, ok := attrs[key]
		return value, ok && len(attrs) == 1
	}

	p.flush()
	kind, tag := nodeTag, "<"+name+">"
	inPre := len(p.nodes) > 0 && p.nodes[len(p.nodes)-1] == node{nodeTag, "<pre>"}
	switch {
	case name == "code" && inPre:
		class, ok := only("class")
		if !ok || !languagePattern.MatchString(class) {
			return bad
		}
		tag = `<code class="` + class + `">`
	case p.inside("code", "pre"):
		return bad // Telegram does not format text inside code
	case name == "a":
		href, ok := only("href")
		if !ok || p.inside("a") {
			return bad
		}
		if strings.TrimSpace(href) == "{url}" {
			p.variables++
			kind, tag = nodeURLTag, ""
			break
		}
		link, err := parseLink(href)
		if err != nil {
			return err
		}
		tag = `<a href="` + escape(link) + `">`
	case name == "span":
		if class, ok := only("class"); !ok || class != "tg-spoiler" {
			return bad
		}
		tag = `<span class="tg-spoiler">`
	case name == "blockquote":
		if p.inside("blockquote") {
			return bad
		}
		if value, ok := only("expandable"); ok && value == "" {
			tag = "<blockquote expandable>"
		} else if len(attrs) > 0 {
			return bad
		}
	case slices.Contains([]string{"b", "strong", "i", "em", "u", "ins", "s", "strike", "del", "tg-spoiler", "code", "pre"}, name):
		if len(attrs) > 0 {
			return bad
		}
	default:
		return bad
	}
	p.add(kind, tag)
	p.open = append(p.open, name)
	p.rest = p.rest[len(source):]
	return nil
}

func (p *parser) blank() bool {
	return !slices.ContainsFunc(p.nodes, func(n node) bool {
		return n.kind == nodeVariable || n.kind == nodeText && strings.TrimSpace(n.value) != ""
	})
}

// parseLink checks an address written by the user in href.
func parseLink(href string) (string, error) {
	bad := badMarkup(`<a>`)
	var link strings.Builder
	for rest := href; rest != ""; {
		if m := variablePattern.FindStringSubmatch(rest); m != nil {
			if !slices.Contains([]string{varStream, varChannel, varTitle, varGame, varURL}, m[1]) {
				return "", problem(domain.TemplateUnknownVariable, m[0])
			}
			return "", bad // only a whole {url} may be used as an address
		}
		size := 1
		text := rest[:1]
		if m := entityPattern.FindString(rest); m != "" {
			decoded, ok := decodeEntity(m)
			if !ok {
				return "", badMarkup(m)
			}
			size, text = len(m), decoded
		}
		link.WriteString(text)
		rest = rest[size:]
	}
	s := strings.TrimSpace(link.String())
	u, err := url.Parse(s)
	if err != nil || len(s) > maxLinkBytes || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", bad
	}
	return s, nil
}

// decodeEntity supports the entities of Telegram: four names and all numbers.
func decodeEntity(s string) (string, bool) {
	name := s[1 : len(s)-1]
	switch name {
	case "lt":
		return "<", true
	case "gt":
		return ">", true
	case "amp":
		return "&", true
	case "quot":
		return `"`, true
	}
	digits, ok := strings.CutPrefix(name, "#")
	if !ok {
		return "", false
	}
	base := 10
	if digits[0] == 'x' || digits[0] == 'X' {
		digits, base = digits[1:], 16
	}
	n, err := strconv.ParseInt(digits, base, 32)
	if err != nil || n == 0 || !utf8.ValidRune(rune(n)) {
		return "", false
	}
	return string(rune(n)), true
}

// cleanText replaces control characters, including line breaks, with spaces.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}
