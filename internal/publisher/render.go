package publisher

import (
	"fmt"
	"html"
	"regexp"
	"strings"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	watchText  = "▶️ Смотреть стрим"
	donateText = "💰 Поддержать стримера"
	ellipsis   = "…"
)

var loginPattern = regexp.MustCompile(`^[a-zA-Z0-9_]{1,25}$`)

// values are the texts of the variables before escaping.
type values struct {
	channel, title, game, url string
}

func (v values) text(name string) string {
	switch name {
	case varStream:
		if v.channel != "" && v.title != "" {
			return v.channel + " — " + v.title
		}
		return v.channel + v.title
	case varChannel:
		return v.channel
	case varTitle:
		return v.title
	case varGame:
		return v.game
	default:
		return v.url
	}
}

// Render builds the caption and the buttons. A template that ValidateTemplate
// accepts never fails here.
func (p *Posts) Render(data domain.PostData) (domain.Post, error) {
	nodes, err := parseTemplate(data.Template)
	if err != nil {
		return domain.Post{}, err
	}
	if !loginPattern.MatchString(data.ChannelLogin) {
		return domain.Post{}, fmt.Errorf("render post: invalid channel login: %w", domain.ErrRejected)
	}
	v := values{
		channel: cleanValue(data.ChannelName),
		title:   cleanValue(data.Title),
		game:    cleanValue(data.Game),
		url:     twitchLink + data.ChannelLogin,
	}
	if v.channel == "" {
		v.channel = data.ChannelLogin
	}
	v = fit(nodes, v)

	keyboard := domain.Keyboard{{{Text: watchText, URL: v.url}}}
	if data.DonateURL != "" {
		text := data.DonateText
		if text == "" {
			text = donateText
		}
		keyboard = append(keyboard, []domain.Button{{Text: text, URL: data.DonateURL}})
	}
	return domain.Post{CaptionHTML: renderHTML(nodes, v), Keyboard: keyboard}, nil
}

func cleanValue(s string) string { return strings.TrimSpace(cleanText(s)) }

func escape(s string) string { return html.EscapeString(s) }

// layout returns the nodes to show. A line whose variables are all empty is
// dropped, so a stream without a category does not leave a lone "🎮". Tags are
// always kept because they may span several lines.
func layout(nodes []node, v values) []node {
	out := make([]node, 0, len(nodes))
	first := true
	for start := 0; start <= len(nodes); {
		end := start
		hasVariable, hasValue := false, false
		for end < len(nodes) && nodes[end].kind != nodeNewline {
			if nodes[end].kind == nodeVariable {
				hasVariable = true
				hasValue = hasValue || v.text(nodes[end].value) != ""
			}
			end++
		}
		if hasVariable && !hasValue {
			for _, n := range nodes[start:end] {
				if n.kind == nodeTag || n.kind == nodeURLTag {
					out = append(out, n)
				}
			}
		} else {
			if !first {
				out = append(out, node{kind: nodeNewline})
			}
			first = false
			out = append(out, nodes[start:end]...)
		}
		start = end + 1
	}
	return out
}

func renderHTML(nodes []node, v values) string {
	var b strings.Builder
	for _, n := range layout(nodes, v) {
		switch n.kind {
		case nodeText:
			b.WriteString(escape(n.value))
		case nodeNewline:
			b.WriteByte('\n')
		case nodeTag:
			b.WriteString(n.value)
		case nodeURLTag:
			b.WriteString(`<a href="` + escape(v.url) + `">`)
		case nodeVariable:
			// Values are inserted once: braces inside them stay plain text.
			text := escape(v.text(n.value))
			if n.value == varStream && text != "" {
				text = `<a href="` + escape(v.url) + `">` + text + `</a>`
			}
			b.WriteString(text)
		}
	}
	return b.String()
}

// visibleLen is the length of the text after Telegram parses the markup.
func visibleLen(nodes []node, v values, dropEmptyLines bool) int {
	if dropEmptyLines {
		nodes = layout(nodes, v)
	}
	total := 0
	for _, n := range nodes {
		switch n.kind {
		case nodeText:
			total += utf16Len(n.value)
		case nodeNewline:
			total++
		case nodeVariable:
			total += utf16Len(v.text(n.value))
		}
	}
	return total
}

// fit shortens the title and, only if that is not enough, the category and the
// channel name. It always succeeds: parseTemplate checked the length without them.
func fit(nodes []node, v values) values {
	for _, field := range []*string{&v.title, &v.game, &v.channel} {
		if visibleLen(nodes, v, true) <= maxCaption {
			break
		}
		full := *field
		if full == "" {
			continue
		}
		*field = ellipsis
		one := visibleLen(nodes, v, true)
		*field = ellipsis + ellipsis
		uses := visibleLen(nodes, v, true) - one
		switch {
		case uses == 0:
			*field = full
		case one > maxCaption:
			*field = ""
		default:
			*field = shorten(full, 1+(maxCaption-one)/uses)
		}
	}
	return v
}

// shorten cuts s to limit UTF-16 code units including the ellipsis.
func shorten(s string, limit int) string {
	if utf16Len(s) <= limit {
		return s
	}
	used, end := 0, 0
	for i, r := range s {
		used += utf16Len(string(r))
		if used > limit-1 {
			break
		}
		end = i + len(string(r))
	}
	// A zero-width joiner without the next emoji is useless.
	cut := strings.TrimRight(s[:end], " \u200d")
	if cut == "" {
		return ""
	}
	return cut + ellipsis
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}
