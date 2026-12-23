package publisher

import (
	"errors"
	"html"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

func data(template string) domain.PostData {
	return domain.PostData{Template: template, ChannelLogin: "my_channel", ChannelName: "My Channel", Title: "Title", Game: "Game"}
}

func render(t *testing.T, d domain.PostData) string {
	t.Helper()
	post, err := (&Posts{}).Render(d)
	if err != nil {
		t.Fatalf("%q: %v", d.Template, err)
	}
	checkCaption(t, post.CaptionHTML)
	return post.CaptionHTML
}

var tagPattern = regexp.MustCompile(`<(/?)([a-z-]+)((?: [a-z]+(?:="[^"<>]*")?)?)>`)

// checkCaption checks the result independently of the parser under test.
func checkCaption(t *testing.T, caption string) {
	t.Helper()
	if !utf8.ValidString(caption) {
		t.Fatal("invalid UTF-8")
	}
	var open []string
	for _, m := range tagPattern.FindAllStringSubmatch(caption, -1) {
		if m[1] == "" {
			open = append(open, m[2])
			continue
		}
		if len(open) == 0 || open[len(open)-1] != m[2] {
			t.Fatalf("unbalanced %q in %q", m[0], caption)
		}
		open = open[:len(open)-1]
	}
	if len(open) > 0 {
		t.Fatalf("unclosed %v in %q", open, caption)
	}
	text := tagPattern.ReplaceAllString(caption, "")
	if strings.ContainsAny(text, `<>"'`) {
		t.Fatalf("not escaped: %q", text)
	}
	visible := html.UnescapeString(text)
	if html.EscapeString(visible) != text {
		t.Fatalf("broken entity in %q", text)
	}
	if n := len(utf16.Encode([]rune(visible))); n > 1024 {
		t.Fatalf("%d units", n)
	}
}

func TestRender(t *testing.T) {
	const link = `<a href="https://www.twitch.tv/my_channel">`
	tests := []struct{ template, want string }{
		{domain.DefaultPostTemplate, "🔴 Стрим начался!\n" + link + "My Channel — Title</a>\n🎮 Game"},
		{"{channel}|{title}|{game}|{url}", "My Channel|Title|Game|https://www.twitch.tv/my_channel"},
		{`<a href="{url}">{title}</a>`, link + "Title</a>"},
		{`<A HREF='https://example.com/?a=1&amp;b="'>x</A>`, `<a href="https://example.com/?a=1&amp;b=&#34;">x</a>`},
		{"} lone { and {} {", "} lone { and {} {"},
		{"a & b > c &lt;b&gt; &#33;", "a &amp; b &gt; c &lt;b&gt; !"},
		{"<b><i>{title}</i></b >", "<b><i>Title</i></b>"},
		{`<pre><code class="language-go">x</code></pre>`, `<pre><code class="language-go">x</code></pre>`},
		{"<blockquote expandable>{game}</blockquote>", "<blockquote expandable>Game</blockquote>"},
		{`<span class="tg-spoiler">x</span><tg-spoiler>y</tg-spoiler>`, `<span class="tg-spoiler">x</span><tg-spoiler>y</tg-spoiler>`},
		{"a\r\nb", "a\nb"},
	}
	for _, tt := range tests {
		if got := render(t, data(tt.template)); got != tt.want {
			t.Errorf("%q:\n got %q\nwant %q", tt.template, got, tt.want)
		}
	}
}

func TestRenderUntrustedValues(t *testing.T) {
	d := data("{stream}|{title}|{game}|{channel}")
	d.Title = `<script>alert("1")</script> {game} &amp; {url}`
	d.Game = "</a><b>'"
	d.ChannelName = "a\"b\n<i>\x00\xff"
	got := render(t, d)
	title := `&lt;script&gt;alert(&#34;1&#34;)&lt;/script&gt; {game} &amp;amp; {url}`
	name := "a&#34;b &lt;i&gt; \uFFFD"
	want := `<a href="https://www.twitch.tv/my_channel">` + name + " — " + title + "</a>|" + title + "|&lt;/a&gt;&lt;b&gt;&#39;|" + name
	if got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}

	d.ChannelLogin = `x"><b>`
	if _, err := (&Posts{}).Render(d); !errors.Is(err, domain.ErrRejected) {
		t.Errorf("bad login: %v", err)
	}
}

func TestRenderEmptyValues(t *testing.T) {
	d := data(domain.DefaultPostTemplate)
	d.Game = " "
	if got := render(t, d); strings.Contains(got, "🎮") || strings.HasSuffix(got, "\n") {
		t.Errorf("the line without a category is left: %q", got)
	}
	d.Title, d.ChannelName = "", ""
	if got := render(t, d); !strings.Contains(got, ">my_channel</a>") {
		t.Errorf("no login instead of the name: %q", got)
	}
	d.Template = "a\n<b>{game}\nb</b>\n{game} {channel}"
	if got := render(t, d); got != "a<b>\nb</b>\n my_channel" {
		t.Errorf("got %q", got)
	}
}

func TestRenderButtons(t *testing.T) {
	d := data("x")
	watch := []domain.Button{{Text: "▶️ Смотреть стрим", URL: "https://www.twitch.tv/my_channel"}}
	check := func(want domain.Keyboard) {
		t.Helper()
		post, err := (&Posts{}).Render(d)
		if err != nil || !slices.EqualFunc(post.Keyboard, want, slices.Equal[[]domain.Button]) {
			t.Errorf("got %v, %v", post.Keyboard, err)
		}
	}
	check(domain.Keyboard{watch})
	d.DonateURL = "https://example.com/d"
	check(domain.Keyboard{watch, {{Text: "💰 Поддержать стримера", URL: d.DonateURL}}})
	d.DonateText = "goal"
	check(domain.Keyboard{watch, {{Text: "goal", URL: d.DonateURL}}})
}

func TestShortening(t *testing.T) {
	visible := func(caption string) string {
		return html.UnescapeString(tagPattern.ReplaceAllString(caption, ""))
	}
	units := func(s string) int { return len(utf16.Encode([]rune(s))) }

	d := data("{title}")
	d.Title = strings.Repeat("я", 1024)
	if got := visible(render(t, d)); got != d.Title {
		t.Error("a caption of exactly 1024 units was changed")
	}
	d.Title += "я"
	if got := visible(render(t, d)); got != strings.Repeat("я", 1023)+"…" {
		t.Errorf("wrong shortening: %d units", units(got))
	}
	// A pair of surrogates does not fit into the last unit.
	d.Title = strings.Repeat("😀", 600)
	if got := visible(render(t, d)); got != strings.Repeat("😀", 511)+"…" {
		t.Errorf("wrong emoji shortening: %d units", units(got))
	}
	d.Title = strings.Repeat("&", 2000)
	if got := render(t, d); got != strings.Repeat("&amp;", 1023)+"…" {
		t.Error("an entity was cut")
	}

	d.Template = "{stream}\n{title}\n{game}"
	got := visible(render(t, d))
	if !strings.HasPrefix(got, "My Channel — &&") || strings.Count(got, "…\n") != 2 || !strings.HasSuffix(got, "\nGame") || units(got) < 1023 {
		t.Errorf("both titles must be shortened: %q", got)
	}

	d.Title, d.Game = "", strings.Repeat("😀", 2000)
	if got := visible(render(t, d)); !strings.HasPrefix(got, "My Channel\n") || !strings.HasSuffix(got, "😀…") || units(got) < 1022 {
		t.Errorf("the category must be shortened: %d units", units(got))
	}
	d.ChannelName, d.Title = strings.Repeat("n", 3000), "t"
	render(t, d)

	// No room for values at all.
	d.Template = strings.Repeat("x", 1023) + "\n{title}"
	d.Title = "long title"
	if got := render(t, d); got != strings.Repeat("x", 1023) {
		t.Error("the title must be dropped")
	}
}

func TestValidateTemplate(t *testing.T) {
	tests := []struct {
		template string
		problem  domain.TemplateProblem
		detail   string
	}{
		{"", domain.TemplateEmpty, ""},
		{" \n\t", domain.TemplateEmpty, ""},
		{"<b> </b>", domain.TemplateEmpty, ""},
		{"{foo}", domain.TemplateUnknownVariable, "{foo}"},
		{"{название}", domain.TemplateUnknownVariable, "{название}"},
		{"{ title }", domain.TemplateUnknownVariable, "{ title }"},
		{"{Title}", domain.TemplateUnknownVariable, "{Title}"},
		{`<a href="https://example.com/{foo}">x</a>`, domain.TemplateUnknownVariable, "{foo}"},
		{strings.Repeat("я", 1025), domain.TemplateTooLong, ""},
		{strings.Repeat("😀", 513), domain.TemplateTooLong, ""},
		{strings.Repeat("x", 1000) + "{url}", domain.TemplateTooLong, ""},
		{"x" + strings.Repeat("<b></b>", 1200), domain.TemplateTooLong, ""},
		{strings.Repeat("{title}", 51), domain.TemplateTooLong, ""},
		{"a < b", domain.TemplateBadMarkup, "<"},
		{"<b>x", domain.TemplateBadMarkup, "<b>"},
		{"x</b>", domain.TemplateBadMarkup, "</b>"},
		{"<b><i>x</b></i>", domain.TemplateBadMarkup, "</b>"},
		{"<font>x</font>", domain.TemplateBadMarkup, "<font>"},
		{"a<br>b", domain.TemplateBadMarkup, "<br>"},
		{"a<br/>b", domain.TemplateBadMarkup, "<br/"},
		{"<!-- x -->", domain.TemplateBadMarkup, "<!--"},
		{`<b class="x">x</b>`, domain.TemplateBadMarkup, "<b>"},
		{"<b", domain.TemplateBadMarkup, "<b"},
		{"&nbsp;", domain.TemplateBadMarkup, "&nbsp;"},
		{"&#0;", domain.TemplateBadMarkup, "&#0;"},
		{"&#xD800;", domain.TemplateBadMarkup, "&#xD800;"},
		{"x\xff", domain.TemplateBadMarkup, ""},
		{`<a>x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="">x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="javascript:alert(1)">x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="tg://user?id=1">x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="https://">x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="https://example.com/{title}">x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="https://example.com" href="https://example.com">x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="https://example.com" onclick="x">x</a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="{url}"><a href="{url}">x</a></a>`, domain.TemplateBadMarkup, "<a>"},
		{`<a href="{url}"><b>{stream}</b></a>`, domain.TemplateBadMarkup, "{stream}"},
		{"<code>{stream}</code>", domain.TemplateBadMarkup, "{stream}"},
		{"<pre>{stream}</pre>", domain.TemplateBadMarkup, "{stream}"},
		{"<code><b>x</b></code>", domain.TemplateBadMarkup, "<b>"},
		{"<pre><code>x</code></pre>", domain.TemplateBadMarkup, "<code>"},
		{`<span class="x">x</span>`, domain.TemplateBadMarkup, "<span>"},
		{"<blockquote><blockquote>x</blockquote></blockquote>", domain.TemplateBadMarkup, "<blockquote>"},
	}
	for _, tt := range tests {
		err := (&Posts{}).ValidateTemplate(tt.template)
		var te *domain.TemplateError
		if !errors.As(err, &te) || te.Problem != tt.problem || te.Detail != tt.detail {
			t.Errorf("%.60q: got %+v", tt.template, te)
		}
	}
	for _, template := range []string{
		strings.Repeat("я", 1024), strings.Repeat("😀", 512), "{game}", "' OR 1=1 --",
		strings.Repeat("&amp;", 1024), "<code>{title}</code>", strings.Repeat("x", 1024-47) + "{url}",
	} {
		if err := (&Posts{}).ValidateTemplate(template); err != nil {
			t.Errorf("%.60q: %v", template, err)
		}
	}
}

func TestFormatGoal(t *testing.T) {
	rub := func(raised, target string) domain.Goal {
		return domain.Goal{Raised: raised, RaisedCurrency: "RUB", Target: target, TargetCurrency: "RUB"}
	}
	tests := []struct {
		goal domain.Goal
		want string
	}{
		{rub("3500", "10000"), "🎯 3 500 / 10 000 ₽ (35%)"},
		{rub("3500.99", "10000.00"), "🎯 3 500 / 10 000 ₽ (35%)"},
		{rub("0", "100"), "🎯 0 / 100 ₽ (0%)"},
		{rub("99.99", "100"), "🎯 99 / 100 ₽ (99%)"},
		{rub("0.29", "0.29"), "🎯 0 / 0 ₽ (100%)"}, // 28% or 99% in floating point
		{rub("1234567.5", "1000000"), "🎯 1 234 567 / 1 000 000 ₽ (123%)"},
		{rub("999999999999999999", "1"), "🎯 999 999 999 999 999 999 / 1 ₽ (99999999999999999900%)"},
		{rub("007", "10"), "🎯 7 / 10 ₽ (70%)"},
		{domain.Goal{Raised: "1", RaisedCurrency: "USD", Target: "3", TargetCurrency: "USD"}, "🎯 1 / 3 USD (33%)"},
		{domain.Goal{Raised: "1", RaisedCurrency: "USD", Target: "3", TargetCurrency: "RUB"}, ""},
		{domain.Goal{Raised: "1", Target: "3"}, ""},
		{domain.Goal{}, ""},
		{rub("1", "0.00"), ""},
		{rub("-1", "10"), ""},
		{rub("1", "-10"), ""},
		{rub("1e3", "10"), ""},
		{rub("1,5", "10"), ""},
		{rub("", "10"), ""},
		{rub("NaN", "10"), ""},
	}
	for _, tt := range tests {
		// The table uses plain spaces for readability.
		if got := strings.ReplaceAll(FormatGoal(tt.goal), "\u00a0", " "); got != tt.want {
			t.Errorf("%+v: got %q, want %q", tt.goal, got, tt.want)
		}
	}
	if got := FormatGoal(rub("3500", "10000")); got != "🎯 3\u00a0500 / 10\u00a0000 ₽ (35%)" {
		t.Errorf("got %q", got)
	}
}

var templateSeeds = []string{
	domain.DefaultPostTemplate, "{", "{}", "{{title}}", "&#x1F600;", "a &amp b", "<b>{game}\n{title}</b>",
	`<a href="{url}">{title}</a>`, `<a href='https://example.com/?a="&lt;'>x</a>`,
	`<pre><code class="language-go">{url}</code></pre>`, "<blockquote expandable>x</blockquote>", "<b", "</", "\xff<",
	strings.Repeat("{stream}\n", 40),
}

func FuzzValidateTemplate(f *testing.F) {
	for _, s := range templateSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, template string) {
		err := (&Posts{}).ValidateTemplate(template)
		_, renderErr := (&Posts{}).Render(data(template))
		if (err == nil) != (renderErr == nil) {
			t.Fatalf("validation and rendering disagree: %v, %v", err, renderErr)
		}
		var te *domain.TemplateError
		if err != nil && !errors.As(err, &te) {
			t.Fatalf("wrong error: %v", err)
		}
	})
}

func FuzzRender(f *testing.F) {
	for i, s := range templateSeeds {
		f.Add(s, "name <b>", "title 😀 {game} \"", "game &amp;", uint16(i*200))
	}
	f.Fuzz(func(t *testing.T, template, name, title, game string, repeat uint16) {
		d := data(template)
		d.ChannelName, d.Title, d.Game = name, title, game
		if len(title) > 0 { // long values are rare in random input
			d.Title = strings.Repeat(title, 1+int(repeat)%(5000/len(title)+1))
		}
		if len(game) > 0 && repeat%2 == 1 {
			d.Game = strings.Repeat(game, 1+int(repeat)%(3000/len(game)+1))
		}
		post, err := (&Posts{}).Render(d)
		if err == nil {
			checkCaption(t, post.CaptionHTML)
		}
	})
}
