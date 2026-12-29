package web

import (
	"bytes"
	"crypto/sha256"
	_ "embed" // page template
	"encoding/base64"
	"html/template"
	"net/http"
	"strings"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

//go:embed templates/page.html
var pageSource string

var (
	pageTemplate = template.Must(template.New("page").Parse(pageSource))
	styleSource  = "'sha256-" + styleHash(pageSource) + "'"
)

// styleHash returns the CSP hash of the only inline style. The style must not
// contain comments and actions: html/template would change it.
func styleHash(source string) string {
	_, rest, _ := strings.Cut(source, "<style>")
	style, _, _ := strings.Cut(rest, "</style>")
	sum := sha256.Sum256([]byte(style))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func contentPolicy(formAction string) string {
	return "default-src 'none'; style-src " + styleSource + "; form-action " + formAction +
		"; frame-ancestors 'none'; base-uri 'none'"
}

// formTargets lists where the Continue form may lead. Chrome applies
// form-action to every redirect after the submission, and the services may send
// a visitor from the authorization address to a login page on a sibling host.
func formTargets(p domain.Provider) string {
	if p == domain.ProviderDonatty {
		return "'self' https://*.donatty.com"
	}
	return "'self' https://*.twitch.tv"
}

// page is the data of the only template. All strings are escaped by it.
type page struct {
	Title    string
	Service  string
	Profile  string
	Account  string
	Text     []string
	Sections []section
	Continue bool
	BotURL   string
}

// section is a titled part of a long page.
type section struct {
	Title string
	Text  []string
}

func serviceName(p domain.Provider) string {
	if p == domain.ProviderDonatty {
		return "Donatty"
	}
	return "Twitch"
}

func profileName(p domain.Profile) string {
	if p.TwitchLogin == "" {
		return "Новый профиль"
	}
	return p.TwitchLogin
}

const (
	textNewLink    = "Создайте новую ссылку в боте или попросите её у того, кто прислал вам эту."
	textManualLink = "Ссылку на донат можно указать в боте вручную, без подключения Donatty."
)

func confirmPage(provider domain.Provider, profile string) page {
	p := page{Title: "Подключение " + serviceName(provider), Service: serviceName(provider), Profile: profile, Continue: true}
	if provider == domain.ProviderDonatty {
		p.Text = []string{
			"Бот увидит имя аккаунта, ссылку на страницу доната и цели сбора.",
			"Донаты, деньги и настройки ему недоступны.",
		}
	} else {
		p.Text = []string{
			"Бот узнает только ID и ник вашего канала. Управлять каналом он не сможет, полученный доступ сразу отзывается.",
		}
	}
	p.Text = append(p.Text, "Продолжайте, только если вы сами запросили ссылку или доверяете тому, кто её прислал.")
	return p
}

func successPage(provider domain.Provider, profile, account string) page {
	return page{
		Title: serviceName(provider) + " подключён", Service: serviceName(provider), Profile: profile, Account: account,
		Text: []string{"Готово, эту страницу можно закрыть. Настройка продолжается в боте."},
	}
}

func failurePage(provider domain.Provider, profile string, reason domain.LoginFailure) page {
	p := page{Service: serviceName(provider), Profile: profile}
	switch reason {
	case domain.LoginDenied:
		p.Title = "Доступ не разрешён"
		p.Text = []string{serviceName(provider) + " сообщил, что вход отменён. Если это вышло случайно, повторите вход из бота."}
		if provider == domain.ProviderDonatty {
			p.Text = append(p.Text, "Donatty отказывает и тогда, когда достигнут лимит подключений приложения.")
		}
	case domain.LoginLimit:
		p.Title = "Достигнут лимит подключений"
		p.Text = []string{"Сейчас бот не может подключить больше аккаунтов " + serviceName(provider) + ". Попробуйте позже."}
	case domain.LoginAccountUsed:
		p.Title = "Аккаунт уже подключён"
		p.Text = []string{"Этот аккаунт " + serviceName(provider) + " работает в другом профиле бота. Отключите его там и повторите вход."}
	case domain.LoginUnavailable:
		p.Title = "Не удалось подключить " + serviceName(provider)
		p.Text = []string{"Сервис временно недоступен. Повторите вход из бота через несколько минут."}
	default:
		p.Title = "Не удалось подключить " + serviceName(provider)
		p.Text = []string{serviceName(provider) + " не подтвердил вход. Повторите его из бота."}
	}
	if provider == domain.ProviderDonatty {
		p.Text = append(p.Text, textManualLink)
	}
	return p
}

func notSavedPage(provider domain.Provider, profile, account string) page {
	return page{
		Title: "Вход выполнен, но не завершён", Service: serviceName(provider), Profile: profile,
		Text: []string{"Вы вошли как " + account + ", но бот не смог закончить подключение.", "Проверьте профиль в боте и при необходимости повторите вход."},
	}
}

var (
	pageBadRequest = page{Title: "Неверный адрес страницы", Text: []string{"В адресе не хватает данных или они повреждены.", textNewLink}}
	pageUnknown    = page{Title: "Ссылка не действует", Text: []string{
		"Она уже использована, отменена или скопирована не полностью.",
		"Если вы только что вошли, результат смотрите в боте.", textNewLink}}
	pageExpired  = page{Title: "Ссылка устарела", Text: []string{"Ссылка на вход действует 30 минут.", textNewLink}}
	pageBrowser  = page{Title: "Вход начат в другом браузере", Text: []string{"Нажать «Продолжить» и войти нужно в одном браузере, с включёнными cookie. Если вход открылся в приложении, скопируйте новую ссылку в Safari или Chrome.", textNewLink}}
	pageNotOwner = page{Title: "Нет доступа к профилю", Text: []string{"Тот, кто создал ссылку, больше не владелец профиля. Новую ссылку может создать нынешний владелец."}}
	pageForeign  = page{Title: "Запрос отклонён", Text: []string{"Он пришёл с другого сайта. Откройте ссылку из бота и нажмите «Продолжить» на странице."}}
	pageDisabled = page{Title: "Donatty сейчас не подключается", Text: []string{"Подключение Donatty в этом боте выключено.", textManualLink}}
	pageBusy     = page{Title: "Слишком много запросов", Text: []string{"Подождите несколько секунд и обновите страницу."}}
	pageInternal = page{Title: "Что-то сломалось", Text: []string{"Попробуйте ещё раз через минуту. Если не поможет, создайте в боте новую ссылку."}}
)

// render writes a page. Nothing is sent if the template fails, so the caller
// always gets a complete page or a plain error.
func (s *Server) render(w http.ResponseWriter, status int, p page) {
	var buf bytes.Buffer
	if err := pageTemplate.Execute(&buf, p); err != nil {
		s.log.Error("page was not rendered", logging.Event("web_render_failed"), logging.Err(err))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w) // the browser may be gone already
}
