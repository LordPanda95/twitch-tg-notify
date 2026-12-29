// Package operator is the operator's panel, notifications about failures,
// broadcasts and maintenance jobs.
package operator

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	pageSize      = 10
	errorsShown   = 15
	errorsWindow  = 24 * time.Hour
	maxTextLen    = 3500
	maxSearchLen  = 50
	buttonBack    = "‹ Назад"
	buttonCancel  = "Отмена"
	textFailed    = "Не получилось. Подробности в логах."
	textForbidden = "Нет доступа."
)

// Connections is the part of domain.DonattyStore used here.
type Connections interface {
	DonattyConnection(ctx context.Context, profileID int64) (domain.DonattyConnection, error)
	CountDonattyConnections(ctx context.Context) (int, error)
}

// States is the part of domain.StreamStore used here.
type States interface {
	StreamState(ctx context.Context, profileID int64) (domain.StreamState, error)
}

// Options configures the panel.
type Options struct {
	// OperatorID is zero if the panel is switched off.
	OperatorID  int64
	Messenger   domain.Messenger
	Posts       domain.PostController
	Store       domain.OperatorStore
	Profiles    domain.ProfileStore
	Members     domain.MemberStore
	Connections Connections
	States      States
	Notifier    domain.ProfileNotifier
	Backup      domain.Backuper
	Health      *Health

	Version      string
	DonattyLimit int
	Timezone     *time.Location
	Logger       *slog.Logger
	Now          func() time.Time
}

// Panel implements domain.OperatorPanel and domain.NewProfileListener.
type Panel struct {
	opts    Options
	log     *slog.Logger
	started time.Time
	// background runs broadcasts, stop interrupts them.
	background sync.WaitGroup
	stop       context.CancelFunc
	life       context.Context //nolint:containedctx // the lifetime of background work

	mu      sync.Mutex
	session session
}

var (
	_ domain.OperatorPanel      = (*Panel)(nil)
	_ domain.NewProfileListener = (*Panel)(nil)
)

type inputKind int

const (
	inputNone inputKind = iota
	inputSearch
	inputBroadcast
	inputMessage
)

// session is the unfinished work of the only operator.
type session struct {
	input     inputKind
	profileID int64
	// draft is a text waiting for a confirmation, draftFor is its profile or
	// zero for a broadcast.
	draft    string
	draftFor int64
	// draftID ties a confirmation button to its text.
	draftID int64
	search  string
	sending bool
}

// New creates a panel.
func New(opts Options) *Panel {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Timezone == nil {
		opts.Timezone = time.UTC
	}
	life, stop := context.WithCancel(context.Background())
	return &Panel{opts: opts, log: logging.Component(opts.Logger, "operator"), started: opts.Now(), life: life, stop: stop}
}

// Close stops a broadcast and waits for it.
func (p *Panel) Close() {
	p.stop()
	p.background.Wait()
}

// IsOperator implements domain.OperatorPanel.
func (p *Panel) IsOperator(userID int64) bool {
	return p.opts.OperatorID != 0 && userID == p.opts.OperatorID
}

// Reset implements domain.OperatorPanel. The draft waits for its confirmation.
func (p *Panel) Reset(userID int64) {
	if !p.IsOperator(userID) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.session.input = inputNone
}

type screen struct {
	html  string
	kb    domain.Keyboard
	alert string
}

func button(text, data string) []domain.Button {
	return []domain.Button{{Text: text, Data: domain.OperatorPrefix + data}}
}

func withID(action string, id int64) string { return action + ":" + strconv.FormatInt(id, 10) }

func confirm(text, yes, action, no string) screen {
	return screen{html: text, kb: domain.Keyboard{button(yes, action), button(buttonCancel, no)}}
}

// Press implements domain.OperatorPanel.
func (p *Panel) Press(ctx context.Context, press domain.Press) error {
	if !p.IsOperator(press.UserID) {
		_ = p.opts.Messenger.AnswerCallback(ctx, press.CallbackID, textForbidden, true)
		return fmt.Errorf("operator panel: %w", domain.ErrForbidden)
	}
	s, err := p.run(ctx, strings.TrimPrefix(press.Data, domain.OperatorPrefix))
	if err != nil {
		s.alert = textFailed
		if errors.Is(err, domain.ErrNotFound) {
			s.alert, err = "Профиль уже удалён.", nil
		} else if errors.Is(err, domain.ErrForbidden) {
			s.alert = textForbidden
		}
	}
	_ = p.opts.Messenger.AnswerCallback(ctx, press.CallbackID, s.alert, s.alert != "")
	if s.html == "" {
		return err
	}
	return errors.Join(err, p.show(ctx, press, s))
}

func (p *Panel) show(ctx context.Context, press domain.Press, s screen) error {
	msg := domain.Message{HTML: s.html, Keyboard: s.kb}
	if press.MessageID != 0 {
		err := p.opts.Messenger.Edit(ctx, press.ChatID, press.MessageID, msg)
		if err == nil || !errors.Is(err, domain.ErrPostNotFound) && !errors.Is(err, domain.ErrRejected) {
			return err
		}
	}
	_, err := p.opts.Messenger.Send(ctx, press.ChatID, msg)
	return err
}

// run performs an action named in callback data.
func (p *Panel) run(ctx context.Context, data string) (screen, error) {
	action, rest, _ := strings.Cut(data, ":")
	switch action {
	case "home":
		return p.home(ctx)
	case "list":
		return p.list(ctx, rest)
	case "find":
		p.wait(inputSearch, 0)
		return screen{html: "🔎 Отправьте ник Twitch или его часть.", kb: domain.Keyboard{button(buttonCancel, "list:all:0")}}, nil
	case "err":
		return p.errors(ctx)
	case "bc":
		p.wait(inputBroadcast, 0)
		return screen{html: "📣 <b>Рассылка</b>\n\nОтправьте текст сообщением. Перед отправкой бот покажет его и число получателей.", kb: domain.Keyboard{button(buttonCancel, "home")}}, nil
	case "send":
		return p.sendDraft(ctx, rest)
	case "reg":
		return p.registration(ctx, rest)
	case "copy":
		return p.backup(ctx)
	case "ntf":
		return p.notifications(ctx, rest)
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return screen{}, domain.ErrForbidden
	}
	profile, err := p.opts.Profiles.Profile(ctx, id)
	if err != nil {
		return screen{}, err
	}
	name := profileName(profile)
	switch action {
	case "p":
		return p.card(ctx, profile, "")
	case "upd":
		return p.refreshPost(ctx, profile)
	case "rm":
		return confirm("🗑 Убрать пост профиля <b>"+name+"</b>? До конца этого стрима новый не появится.", "Да, убрать", withID("rmy", id), withID("p", id)), nil
	case "rmy":
		err := p.opts.Posts.TakeDown(ctx, id)
		return p.done(ctx, profile, "post_take_down", "🗑 Пост убран.", err, true)
	case "bl":
		return confirm("⛔ Заблокировать профиль <b>"+name+"</b>? Бот уберёт пост, перестанет следить за стримом и сообщит владельцу.", "Да, заблокировать", withID("bly", id), withID("p", id)), nil
	case "bly":
		return p.block(ctx, profile, true)
	case "ub":
		return p.block(ctx, profile, false)
	case "msg":
		p.wait(inputMessage, id)
		return screen{html: "✉️ Отправьте текст для владельца профиля <b>" + name + "</b>.", kb: domain.Keyboard{button(buttonCancel, withID("p", id))}}, nil
	}
	return screen{}, domain.ErrForbidden
}

func (p *Panel) wait(kind inputKind, profileID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.session.input, p.session.profileID = kind, profileID
}

// Text implements domain.OperatorPanel.
func (p *Panel) Text(ctx context.Context, press domain.Press, text string) (bool, error) {
	if !p.IsOperator(press.UserID) {
		return false, nil
	}
	p.mu.Lock()
	kind, id := p.session.input, p.session.profileID
	p.session.input = inputNone
	p.mu.Unlock()
	var s screen
	var err error
	switch kind {
	case inputNone:
		return false, nil
	case inputSearch:
		p.mu.Lock()
		p.session.search = string([]rune(text)[:min(len([]rune(text)), maxSearchLen)])
		p.mu.Unlock()
		s, err = p.list(ctx, "find:0")
	default:
		s, err = p.draft(ctx, kind, id, text)
	}
	if err != nil {
		s = screen{html: textFailed, kb: domain.Keyboard{button(buttonBack, "home")}}
	}
	return true, errors.Join(err, p.show(ctx, press, s))
}

func (p *Panel) draft(ctx context.Context, kind inputKind, profileID int64, text string) (screen, error) {
	if len([]rune(text)) > maxTextLen {
		p.wait(kind, profileID)
		return screen{html: fmt.Sprintf("❌ Текст длиннее %d символов. Отправьте покороче.", maxTextLen), kb: domain.Keyboard{button(buttonCancel, "home")}}, nil
	}
	to, no := "владельцу", withID("p", profileID)
	if kind == inputBroadcast {
		owners, err := p.opts.Members.ReachableOwners(ctx)
		if err != nil {
			return screen{}, err
		}
		to, no = fmt.Sprintf("всем владельцам, получателей: %d", len(owners)), "home"
	}
	p.mu.Lock()
	p.session.draft, p.session.draftFor = text, profileID
	p.session.draftID = max(p.session.draftID+1, p.opts.Now().Unix()) // unique after a restart too
	send := withID("send", p.session.draftID)
	p.mu.Unlock()
	return confirm("Отправить "+to+"?\n\n"+html.EscapeString(text), "Да, отправить", send, no), nil
}

func (p *Panel) home(ctx context.Context) (screen, error) {
	now := p.opts.Now()
	st, err := p.opts.Store.Stats(ctx, now.Add(-errorsWindow))
	if err != nil {
		return screen{}, err
	}
	closed, err := p.opts.Store.AppState(ctx, domain.StateRegistrationClosed)
	if err != nil {
		return screen{}, err
	}
	donatty := strconv.Itoa(st.DonattyConnected)
	if p.opts.DonattyLimit > 0 {
		donatty += fmt.Sprintf(" из %d", p.opts.DonattyLimit)
	}
	registration := "открыта"
	if closed != "" {
		registration = "закрыта"
	}
	h := p.opts.Health
	return screen{
		html: fmt.Sprintf("🛠 <b>Оператор</b>\nПрофили: %d (включено %d, заблокировано %d)\nСейчас в эфире: %d\nDonatty: подключено %s\nОшибки за сутки: %d\n"+
			"Twitch %s  Telegram %s  Donatty %s\nКопия БД: %s\nВерсия %s, работает %s",
			st.Profiles, st.Enabled, st.Blocked, st.Live, donatty, st.Errors,
			h.Icon(domain.ServiceTwitch), h.Icon(domain.ServiceTelegram), h.Icon(domain.ServiceDonatty),
			p.lastBackupText(ctx, now), html.EscapeString(p.opts.Version), uptime(now.Sub(p.started))),
		kb: domain.Keyboard{
			{button("👥 Профили", "list:all:0")[0], button("🔴 В эфире", "list:live:0")[0]},
			{button("⚠️ Ошибки", "err")[0], button("📣 Рассылка", "bc")[0]},
			button("🚪 Регистрация: "+registration, "reg"),
			{button("💾 Сделать копию", "copy")[0], button("🔔 Уведомления", "ntf")[0]},
			{{Text: buttonBack, Data: "list"}},
		},
	}, nil
}

func uptime(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%d дн.", int(d.Hours())/24)
	case d >= time.Hour:
		return fmt.Sprintf("%d ч", int(d.Hours()))
	}
	return fmt.Sprintf("%d мин", int(d.Minutes()))
}

// day shows a time in the operator's time zone.
func (p *Panel) day(t, now time.Time) string {
	t, now = t.In(p.opts.Timezone), now.In(p.opts.Timezone)
	switch t.Format(time.DateOnly) {
	case now.Format(time.DateOnly):
		return "сегодня, " + t.Format("15:04")
	case now.AddDate(0, 0, -1).Format(time.DateOnly):
		return "вчера, " + t.Format("15:04")
	}
	return t.Format("02.01.2006, 15:04")
}

func (p *Panel) lastBackup(ctx context.Context) (time.Time, error) {
	v, err := p.opts.Store.AppState(ctx, domain.StateLastBackupAt)
	if err != nil || v == "" {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse backup time: %w", err)
	}
	return t, nil
}

func (p *Panel) lastBackupText(ctx context.Context, now time.Time) string {
	t, err := p.lastBackup(ctx)
	if err != nil || t.IsZero() {
		return "нет"
	}
	return p.day(t, now)
}

func profileName(p domain.Profile) string {
	if p.TwitchLogin == "" {
		return "Новый профиль"
	}
	return html.EscapeString(p.TwitchLogin)
}

var filterNames = []struct {
	filter domain.ProfileFilter
	text   string
}{{domain.FilterAll, "Все"}, {domain.FilterLive, "🔴 В эфире"}, {domain.FilterErrors, "⚠️ С ошибками"}, {domain.FilterBlocked, "⛔ Блок"}}

// list shows a page of profiles, args are "<filter>:<page>" (FR-47). The
// filter "find" uses the last search.
func (p *Panel) list(ctx context.Context, args string) (screen, error) {
	name, number, _ := strings.Cut(args, ":")
	page, err := strconv.Atoi(number)
	if err != nil || page < 0 || page > 1000 {
		return screen{}, domain.ErrForbidden
	}
	q := domain.ProfileQuery{Limit: pageSize, Offset: page * pageSize, ErrorsSince: p.opts.Now().Add(-errorsWindow)}
	title := ""
	for _, f := range filterNames {
		if name == string(f.filter) {
			q.Filter, title = f.filter, f.text
		}
	}
	if name == "find" {
		p.mu.Lock()
		q.Filter, q.Search = domain.FilterAll, p.session.search
		p.mu.Unlock()
		title = "🔎 " + html.EscapeString(q.Search)
	}
	if title == "" {
		return screen{}, domain.ErrForbidden
	}
	found, total, err := p.opts.Store.FindProfiles(ctx, q)
	if err != nil {
		return screen{}, err
	}
	s := screen{html: fmt.Sprintf("👥 <b>Профили</b>: %s\nНайдено: %d", title, total)}
	if total > pageSize {
		s.html += fmt.Sprintf(", страница %d из %d", page+1, (total+pageSize-1)/pageSize)
	}
	for _, f := range found {
		label := f.Profile.TwitchLogin
		if label == "" {
			label = fmt.Sprintf("Новый профиль №%d", f.Profile.ID)
		}
		s.kb = append(s.kb, button(icon(f)+" "+label, withID("p", f.Profile.ID)))
	}
	var nav []domain.Button
	if page > 0 {
		nav = append(nav, button("‹", fmt.Sprintf("list:%s:%d", name, page-1))...)
	}
	if (page+1)*pageSize < total {
		nav = append(nav, button("›", fmt.Sprintf("list:%s:%d", name, page+1))...)
	}
	if nav != nil {
		s.kb = append(s.kb, nav)
	}
	var row []domain.Button
	for _, f := range filterNames {
		if name != string(f.filter) {
			row = append(row, button(f.text, "list:"+string(f.filter)+":0")...)
		}
	}
	s.kb = append(s.kb, row[:2], row[2:], button("🔎 Найти", "find"), button(buttonBack, "home"))
	return s, nil
}

func icon(s domain.ProfileStatus) string {
	switch {
	case s.Profile.Blocked:
		return "⛔"
	case s.Profile.Enabled && s.State.IsLive:
		return "🔴"
	case s.Profile.Enabled:
		return "🟢"
	}
	return "⏸"
}

// card shows a profile without its settings and tokens (FR-49).
func (p *Panel) card(ctx context.Context, profile domain.Profile, note string) (screen, error) {
	status, err := p.status(ctx, profile)
	if err != nil {
		return screen{}, err
	}
	members, err := p.opts.Members.Members(ctx, profile.ID)
	if err != nil {
		return screen{}, err
	}
	conn, err := p.opts.Connections.DonattyConnection(ctx, profile.ID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return screen{}, err
	}
	donatty := map[domain.DonattyStatus]string{"": "не подключён", domain.DonattyReconnectRequired: "нужно переподключить"}[conn.Status]
	if donatty == "" {
		donatty = "подключён"
	}
	state := "выключен"
	switch {
	case profile.Blocked:
		state = "заблокирован"
	case profile.Enabled && status.State.IsLive:
		state = "включён, в эфире"
	case profile.Enabled:
		state = "включён"
	}
	channel := "не выбран"
	if profile.TelegramChannelID != 0 {
		channel = "«" + html.EscapeString(profile.TelegramChannelTitle) + "», прав нет"
		if profile.ChannelOK {
			channel = "«" + html.EscapeString(profile.TelegramChannelTitle) + "», права есть"
		}
	}
	owner, admins := "нет", 0
	for _, m := range members {
		if m.Role == domain.RoleOwner {
			owner = html.EscapeString(m.Name)
			if !m.Reachable {
				owner += " (заблокировал бота)"
			}
		} else {
			admins++
		}
	}
	now := p.opts.Now()
	post := "нет"
	if status.State.HasPost() {
		post = fmt.Sprintf("обновлён %d мин назад", int(now.Sub(status.State.LastPostUpdateAt).Minutes()))
	}
	last := "нет"
	if e, err := p.opts.Store.LastProfileError(ctx, profile.ID); err == nil {
		last = html.EscapeString(errorName(e.Event)) + ", " + p.day(e.CreatedAt, now)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return screen{}, err
	}
	id := profile.ID
	s := screen{
		html: fmt.Sprintf("<b>%s</b>  %s %s\nКанал: %s\nDonatty: %s\nВладелец: %s, администраторов: %d\nПост: %s\nПоследняя ошибка: %s",
			profileName(profile), icon(status), state, channel, donatty, owner, admins, post, last),
	}
	if note != "" {
		s.html = note + "\n\n" + s.html
	}
	if status.State.HasPost() {
		s.kb = append(s.kb, []domain.Button{button("🔄 Обновить пост", withID("upd", id))[0], button("🗑 Убрать пост", withID("rm", id))[0]})
	}
	s.kb = append(s.kb, button("✉️ Написать владельцу", withID("msg", id)))
	if profile.Blocked {
		s.kb = append(s.kb, button("✅ Разблокировать", withID("ub", id)))
	} else {
		s.kb = append(s.kb, button("⛔ Заблокировать", withID("bl", id)))
	}
	s.kb = append(s.kb, button(buttonBack, "list:all:0"))
	return s, nil
}

func (p *Panel) errors(ctx context.Context) (screen, error) {
	now := p.opts.Now()
	list, err := p.opts.Store.RecentErrors(ctx, now.Add(-7*24*time.Hour), errorsShown)
	if err != nil {
		return screen{}, err
	}
	var b strings.Builder
	b.WriteString("⚠️ <b>Последние ошибки</b>\n")
	if len(list) == 0 {
		b.WriteString("\nЗа 7 дней ошибок нет.")
	}
	for _, e := range list {
		name := "профиль удалён"
		if profile, err := p.opts.Profiles.Profile(ctx, e.ProfileID); err == nil {
			name = profileName(profile)
		}
		fmt.Fprintf(&b, "\n%s — %s: %s", p.day(e.CreatedAt, now), name, html.EscapeString(errorName(e.Event)))
	}
	return screen{html: b.String(), kb: domain.Keyboard{button("Профили с ошибками", "list:errors:0"), button(buttonBack, "home")}}, nil
}

func errorName(event string) string {
	switch event {
	case "post_publish_failed":
		return "пост не опубликован"
	case "post_update_failed":
		return "пост не обновлён"
	case "post_remove_failed":
		return "пост не убран"
	case "post_outcome_unknown":
		return "Telegram не подтвердил публикацию"
	case "post_render_failed":
		return "пост не собрался"
	}
	return event
}
