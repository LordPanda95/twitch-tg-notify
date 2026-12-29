package menu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/storage"
)

const (
	owner    = int64(101)
	admin    = int64(102)
	stranger = int64(103)
	channel  = int64(-1000000000000)
	sqlText  = "' OR 1=1 --"
)

type sent struct {
	chat int64
	id   int64
	msg  domain.Message
}

// world is a Telegram chat with a real database and fake services.
type world struct {
	*Menu
	t     *testing.T
	store *storage.Store
	now   time.Time
	logs  bytes.Buffer

	last      sent
	all       []sent
	nextID    int64
	deleted   []int64
	alerts    []string
	answers   int
	hidden    int
	requested *domain.ChannelRequest
	sendErr   map[int64]error
	editErr   error
	user, bot domain.ChatMember
	botErr    error

	posts      []string
	postErr    error
	again      error
	notRemoved bool
	examples   []domain.PostData
	off        bool
	disconnect error
	created    []int64
	operator   int64
	operated   []string
	templates  error
}

var full = domain.ChatMember{Admin: true, CanPost: true, CanEdit: true, CanDelete: true}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, now: time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC), nextID: 1000, sendErr: map[int64]error{}, user: full, bot: full}
	dir := t.TempDir()
	var err error
	w.store, err = storage.Open(t.Context(), storage.Options{
		Path: filepath.Join(dir, "bot.db"), BackupDir: filepath.Join(dir, "b"), Key: bytes.Repeat([]byte{1}, 32), Now: func() time.Time { return w.now },
	})
	w.must(err)
	t.Cleanup(func() { _ = w.store.Close() })
	w.restart()
	return w
}

func (w *world) restart() {
	w.Menu = New(Options{
		Messenger: w, Publisher: fakePublisher{w}, Posts: fakePosts{w}, Profiles: w.store, Members: w.store, Logins: w.store, States: w.store,
		Connections: w.store, Donatty: fakeDonatty{w}, Operator: fakeOperator{w}, NewProfiles: w,
		PublicURL: "https://bot.example.com", Limits: domain.ProfileLimits{Total: 10, PerUser: 2}, DonattyLimit: 1,
		Logger: slog.New(slog.NewTextHandler(&w.logs, nil)), Now: func() time.Time { return w.now },
	})
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) Send(_ context.Context, chat int64, msg domain.Message) (int64, error) {
	if err := w.sendErr[chat]; err != nil {
		return 0, err
	}
	w.nextID++
	w.last = sent{chat, w.nextID, msg}
	w.all = append(w.all, w.last)
	return w.nextID, nil
}

func (w *world) Edit(_ context.Context, chat, id int64, msg domain.Message) error {
	if w.editErr != nil {
		return w.editErr
	}
	w.last = sent{chat, id, msg}
	w.all = append(w.all, w.last)
	return nil
}

func (w *world) Delete(_ context.Context, _, id int64) error {
	w.deleted = append(w.deleted, id)
	return nil
}

func (w *world) AnswerCallback(_ context.Context, _, text string, _ bool) error {
	w.answers++
	if text != "" {
		w.alerts = append(w.alerts, text)
	}
	return nil
}

func (w *world) RequestChannel(_ context.Context, _ int64, req domain.ChannelRequest) (int64, error) {
	w.requested = &req
	w.nextID++
	return w.nextID, nil
}

func (w *world) HideKeyboard(context.Context, int64, string) (int64, error) {
	w.hidden++
	w.nextID++
	return w.nextID, nil
}
func (w *world) Member(context.Context, int64, int64) (domain.ChatMember, error) { return w.user, nil }
func (w *world) BotMember(context.Context, int64) (domain.ChatMember, error)     { return w.bot, w.botErr }
func (w *world) BotUsername(context.Context) (string, error)                     { return "example_bot", nil }
func (w *world) ProfileCreated(_ context.Context, id int64)                      { w.created = append(w.created, id) }

type fakePublisher struct{ *world }

func (f fakePublisher) ValidateTemplate(string) error { return f.templates }
func (f fakePublisher) Render(d domain.PostData) (domain.Post, error) {
	f.examples = append(f.examples, d)
	return domain.Post{CaptionHTML: "x"}, nil
}
func (f fakePublisher) Send(_ context.Context, chat int64, _ domain.Post, _ domain.Image) (domain.PostRef, error) {
	return domain.PostRef{ChannelID: chat, MessageID: 1}, nil
}
func (fakePublisher) EditMedia(context.Context, domain.PostRef, domain.Post, domain.Image) error {
	return nil
}
func (fakePublisher) EditCaption(context.Context, domain.PostRef, domain.Post) error { return nil }
func (fakePublisher) Remove(context.Context, domain.PostRef) (domain.RemoveResult, error) {
	return domain.PostDeleted, nil
}

type fakePosts struct{ *world }

func (f fakePosts) note(s string) error { f.posts = append(f.posts, s); return f.postErr }

func (f fakePosts) Refresh(context.Context, int64) error { return f.note("refresh") }
func (f fakePosts) Change(ctx context.Context, _ int64, mutate func(context.Context) error) error {
	if err := mutate(ctx); err != nil {
		return err
	}
	return f.note("change")
}
func (f fakePosts) TakeDown(context.Context, int64) error     { return f.note("takedown") }
func (f fakePosts) PublishAgain(context.Context, int64) error { _ = f.note("again"); return f.again }
func (f fakePosts) ChannelRightsChanged(_ context.Context, id int64, ok bool) error {
	return f.note(fmt.Sprint("rights ", id, " ", ok))
}
func (f fakePosts) Delete(ctx context.Context, _ int64, erase func(context.Context) error) (bool, error) {
	f.posts = append(f.posts, "delete")
	return !f.notRemoved, erase(ctx)
}

type fakeDonatty struct{ *world }

func (f fakeDonatty) Enabled() bool                    { return !f.off }
func (fakeDonatty) AuthorizeURL(string, string) string { return "" }
func (fakeDonatty) Connect(context.Context, int64, string, string) (domain.DonattyAccount, error) {
	return domain.DonattyAccount{}, nil
}
func (f fakeDonatty) Disconnect(ctx context.Context, id int64) error {
	if err := f.store.DeleteDonattyConnection(ctx, id); err != nil {
		return err
	}
	return f.disconnect
}

type fakeOperator struct{ *world }

func (f fakeOperator) IsOperator(id int64) bool { return f.operator != 0 && id == f.operator }
func (f fakeOperator) Press(_ context.Context, p domain.Press) error {
	f.operated = append(f.operated, p.Data)
	return nil
}
func (f fakeOperator) Text(_ context.Context, _ domain.Press, text string) (bool, error) {
	f.operated = append(f.operated, text)
	return text == "handled", nil
}
func (fakeOperator) Reset(int64) {}

func from(id int64) models.User { return models.User{ID: id, FirstName: "<b>Name", LastName: "&"} }

// press sends callback data as if any client had made it up.
func (w *world) press(user int64, data string) {
	w.t.Helper()
	w.now = w.now.Add(time.Second)
	w.alerts = nil
	w.HandleUpdate(w.t.Context(), &models.Update{CallbackQuery: &models.CallbackQuery{ID: "q", From: from(user), Data: data,
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: 500, Chat: models.Chat{ID: user, Type: models.ChatTypePrivate}}}}})
}

func (w *world) message(user int64, edit func(*models.Message)) {
	w.t.Helper()
	w.now = w.now.Add(time.Second)
	u := from(user)
	msg := &models.Message{ID: 1, From: &u, Chat: models.Chat{ID: user, Type: models.ChatTypePrivate}}
	edit(msg)
	w.HandleUpdate(w.t.Context(), &models.Update{Message: msg})
}

func (w *world) text(user int64, text string) {
	w.t.Helper()
	w.message(user, func(m *models.Message) { m.Text = text })
}

func (w *world) want(parts ...string) {
	w.t.Helper()
	for _, p := range parts {
		if !strings.Contains(w.last.msg.HTML, p) {
			w.t.Fatalf("screen has no %q:\n%s", p, w.last.msg.HTML)
		}
	}
}

// button returns the data or the URL of a button with this text.
func (w *world) button(text string) string {
	w.t.Helper()
	for _, row := range w.last.msg.Keyboard {
		for _, b := range row {
			if strings.Contains(b.Text, text) {
				return b.Data + b.URL
			}
		}
	}
	w.t.Fatalf("no button %q in %v", text, w.last.msg.Keyboard)
	return ""
}

func (w *world) hasButton(text string) bool {
	for _, row := range w.last.msg.Keyboard {
		for _, b := range row {
			if strings.Contains(b.Text, text) {
				return true
			}
		}
	}
	return false
}

func (w *world) profile(id int64) domain.Profile {
	w.t.Helper()
	p, err := w.store.Profile(w.t.Context(), id)
	w.must(err)
	return p
}

// ready creates a configured profile with an owner and an administrator.
func (w *world) ready() int64 {
	w.t.Helper()
	ctx := w.t.Context()
	w.must(w.store.SaveUser(ctx, owner, "Owner"))
	w.must(w.store.SaveUser(ctx, admin, "<i>Admin"))
	p, err := w.store.CreateProfile(ctx, owner, domain.ProfileLimits{Total: 10, PerUser: 5})
	w.must(err)
	w.must(w.store.SetTwitch(ctx, p.ID, domain.TwitchUser{ID: "10", Login: "my_channel"}))
	w.must(w.store.SetTelegramChannel(ctx, p.ID, channel, "Мой <канал>"))
	w.must(w.store.SetSetupStep(ctx, p.ID, domain.StepDone))
	w.must(w.store.CreateInvite(ctx, p.ID, fmt.Sprint("h", p.ID), w.now.Add(time.Hour)))
	_, err = w.store.AcceptInvite(ctx, fmt.Sprint("h", p.ID), admin)
	w.must(err)
	return p.ID
}

func (w *world) connect(id int64) {
	w.t.Helper()
	w.must(w.store.SaveDonattyConnection(w.t.Context(), domain.DonattyConnection{ProfileID: id,
		Account: domain.DonattyAccount{StreamerID: "s", DisplayName: "<u>Acc", DonatePageURL: "https://example.com/page"},
		Tokens:  domain.DonattyTokens{Access: "access-secret", Refresh: "refresh-secret", AccessExpiresAt: w.now, RefreshedAt: w.now}}, 0))
}

func (w *world) login(id int64, p domain.Provider) domain.Login {
	return domain.Login{Provider: p, ProfileID: id, TelegramID: owner}
}

// Acceptance items 1 and 2: from /start to a working profile with buttons only.
func TestWizard(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	w.text(owner, "/start")
	w.want("Привет")
	w.press(owner, w.button("Новый профиль"))
	w.want("Шаг 1 из 5")
	if len(w.created) != 1 {
		t.Error("the operator was not told")
	}
	id := w.created[0]

	w.press(owner, w.button("Подключить Twitch"))
	link := w.button("Войти через Twitch")
	if !regexp.MustCompile(`^https://bot\.example\.com/connect/[\w-]{43}$`).MatchString(link) {
		t.Fatalf("link %q", link)
	}
	login, err := w.store.LoginByLink(ctx, domain.HashCode(strings.TrimPrefix(link, "https://bot.example.com/connect/")))
	w.must(err)
	if login.ProfileID != id || login.TelegramID != owner || login.Provider != domain.ProviderTwitch || !login.ExpiresAt.Equal(w.now.Add(30*time.Minute)) {
		t.Errorf("login %+v", login)
	}
	w.must(w.TwitchConnected(ctx, login, domain.TwitchUser{ID: "10", Login: "my_channel"}))
	w.want("Twitch подключён", "my_channel")

	w.restart() // FR-7
	w.press(owner, w.button("Продолжить"))
	w.want("Шаг 2 из 5")
	w.press(owner, w.button("Где это взять"))
	w.want("Как добавить бота в канал", "101")
	w.press(owner, w.button("Назад"))
	w.press(owner, w.button("Выбрать канал"))
	if w.requested == nil || int64(w.requested.RequestID) != id {
		t.Fatalf("request %+v", w.requested)
	}
	w.message(owner, func(m *models.Message) {
		m.ChatShared = &models.ChatShared{RequestID: int(id), ChatID: channel, Title: "<b>Канал"}
	})
	w.want("Шаг 3 из 5", "«&lt;b&gt;Канал» подключён")
	if w.hidden == 0 {
		t.Error("the keyboard must be removed")
	}

	w.press(owner, w.button("Подключить Donatty"))
	w.button("Подключить Donatty")
	w.must(w.DonattyConnected(ctx, w.login(id, domain.ProviderDonatty), domain.DonattyAccount{DisplayName: "Acc", DonatePageURL: "https://example.com/page"}))
	w.want("Donatty подключён", "Acc")
	w.press(owner, w.button("Продолжить"))
	w.want("Шаг 4 из 5")
	w.press(owner, w.button("Показать пример"))
	w.want("Шаг 5 из 5", "Так будет выглядеть пост")
	if d := w.examples[0]; d.ChannelLogin != "my_channel" || d.DonateURL != "https://example.com/page" {
		t.Errorf("example %+v", d)
	}
	w.press(owner, w.button("Включить"))
	w.want("🟢", "бот включён", "Стрим: не идёт")
	p := w.profile(id)
	if !p.Enabled || p.SetupStep != domain.StepDone || p.DonateURL != "https://example.com/page" || p.DonateURLManual || p.TelegramChannelID != channel {
		t.Errorf("profile %+v", p)
	}
	if !slices.Contains(w.posts, "refresh") {
		t.Error("enabling must ask for a post")
	}
}

func TestWizardCancelKeepsStep(t *testing.T) {
	w := newWorld(t)
	w.press(owner, "new")
	id := w.created[0]
	w.press(owner, w.button("Отмена"))
	w.want("Настройка не закончена", "Новый профиль")
	if w.hasButton("Включить") {
		t.Error("an unfinished profile cannot be enabled (FR-8)")
	}
	w.press(owner, data("on", id))
	if len(w.alerts) != 1 || w.profile(id).Enabled {
		t.Error("enabled without channels")
	}
	w.press(owner, w.button("Продолжить настройку"))
	w.want("Шаг 1 из 5")
	w.must(w.store.SetSetupStep(t.Context(), id, domain.StepDonation))
	w.off = true
	w.press(owner, data("wiz", id))
	if w.hasButton("Donatty") {
		t.Error("the button must be hidden without an application")
	}
	w.press(owner, w.button("Пропустить"))
	w.want("Шаг 4 из 5")
}

// FR-2, FR-3 and acceptance item 4: every button is pressed by everybody.
func TestForgedCallbacks(t *testing.T) {
	for name, a := range actions {
		t.Run(name, func(t *testing.T) {
			for _, user := range []int64{stranger, admin} {
				w := newWorld(t)
				id := w.ready()
				w.connect(id)
				w.must(w.store.SaveUser(t.Context(), stranger, "s"))
				before := w.profile(id)
				members, _ := w.store.Members(t.Context(), id)
				w.press(user, data(name, id, admin))
				denied := len(w.alerts) == 1 && strings.Contains(w.alerts[0], "Нет доступа")
				if want := user == stranger || a.ownerOnly; denied != want {
					t.Fatalf("user %d: denied %v, want %v", user, denied, want)
				}
				if !denied {
					continue
				}
				after, _ := w.store.Members(t.Context(), id)
				if w.profile(id) != before || !slices.Equal(members, after) || len(w.posts) != 0 || len(w.all) != 0 {
					t.Error("a refused action has changed something")
				}
				if _, err := w.store.DonattyConnection(t.Context(), id); err != nil {
					t.Error("donatty was disconnected")
				}
			}
		})
	}
	// The table of FR-2.
	for _, name := range []string{"tw", "ch", "don", "donoffy", "link", "linkdel", "linkrepl", "inv", "adm", "rmy", "owny", "dely", "again", "skip"} {
		if !actions[name].ownerOnly {
			t.Errorf("%s must be closed for administrators", name)
		}
	}
	for _, name := range []string{"home", "text", "img", "goal", "pv", "on", "off"} {
		if actions[name].ownerOnly {
			t.Errorf("%s must be open for administrators", name)
		}
	}
}

func TestMalformedCallbacks(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	for _, d := range []string{"", "home", "home:", "home:999", "home:-1", "nope:1", "home:1:2:3", "HOME:1", sqlText, "home:1' OR 1=1", "rmy:" + strings.Repeat("9", 40), "\x00"} {
		w.press(stranger, d)
		if len(w.alerts) != 1 || len(w.all) != 0 {
			t.Errorf("%q: alerts %v", d, w.alerts)
		}
	}
	// The owner cannot be removed or replaced through forged IDs.
	for _, d := range []string{data("rm", id, owner), data("own", id, stranger)} {
		w.press(owner, d)
		if len(w.alerts) != 1 {
			t.Errorf("%q was accepted", d)
		}
	}
	w.press(owner, data("rmy", id, owner))
	w.press(owner, data("owny", id, stranger))
	if role, err := w.store.Role(t.Context(), id, owner); err != nil || role != domain.RoleOwner {
		t.Errorf("role %v %v", role, err)
	}
}

func TestInputChecksRoleAgain(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.press(admin, data("text", id))
	w.must(w.store.RemoveAdmin(t.Context(), id, admin))
	w.text(admin, "hacked")
	if w.profile(id).PostTemplate != domain.DefaultPostTemplate {
		t.Error("a removed administrator has changed the text")
	}
	w.want("Нет доступа")

	w.press(owner, data("link", id))
	w.must(w.store.SaveUser(t.Context(), stranger, "s"))
	w.must(w.store.CreateInvite(t.Context(), id, "x", w.now.Add(time.Hour)))
	_, err := w.store.AcceptInvite(t.Context(), "x", stranger)
	w.must(err)
	w.must(w.store.TransferOwnership(t.Context(), id, owner, stranger, 5))
	w.text(owner, "https://example.com/mine")
	if w.profile(id).DonateURL != "" {
		t.Error("a former owner has changed the link")
	}
	// The channel choice is checked too.
	w.message(owner, func(m *models.Message) { m.ChatShared = &models.ChatShared{RequestID: int(id), ChatID: -5, Title: "x"} })
	if w.profile(id).TelegramChannelID != channel {
		t.Error("a former owner has changed the channel")
	}
}

func TestOperatorPanelIsHidden(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.press(owner, "o:home")
	w.press(owner, data("home", id))
	if len(w.operated) != 0 || w.hasButton("Оператор") {
		t.Error("the panel is visible")
	}
	w.operator = owner
	w.press(owner, data("home", id))
	w.press(owner, w.button("Оператор"))
	w.text(owner, "handled")
	w.text(owner, "/start")
	if !slices.Equal(w.operated, []string{"o:home", "handled"}) {
		t.Errorf("operated %v", w.operated)
	}
}

func TestSettingsButtonsDependOnRole(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.press(owner, data("set", id))
	for _, b := range []string{"Twitch", "Telegram-канал", "Donatty", "Ссылка", "Прогресс: вкл", "Текст", "Запасная картинка", "Администраторы", "Удалить"} {
		w.button(b)
	}
	w.press(admin, data("set", id))
	for _, b := range []string{"Twitch", "Telegram-канал", "Donatty", "Ссылка", "Администраторы", "Удалить"} {
		if w.hasButton(b) {
			t.Errorf("an administrator sees %q", b)
		}
	}
	w.press(admin, w.button("Прогресс"))
	w.want("выключен")
	if w.profile(id).GoalEnabled {
		t.Error("not switched")
	}
}

func TestInputs(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	for _, bad := range []string{
		"http://example.com", "javascript:alert(1)", "data:text/html,x", "tg://resolve?domain=x", "https://u:p@example.com", "https://u@example.com",
		"https://example.com/" + strings.Repeat("a", 2048), sqlText, "https://", "https://localhost", "https://exa mple.com", "https://example.com/\nx",
		"example.com", "https:example.com", "https://example..com", "https://[::1]/", "https://example.com\\@evil.example",
	} {
		w.press(owner, data("link", id))
		w.text(owner, bad)
		w.want("не подходит")
		if got := w.profile(id).DonateURL; got != "" {
			t.Errorf("%q was saved", got)
		}
		w.text(owner, "/start") // forget the input
	}
	w.press(owner, data("link", id))
	w.text(owner, "https://example.com/donate?a=1&b=<x>")
	w.want("Ссылка на донат сохранена")
	if p := w.profile(id); p.DonateURL != "https://example.com/donate?a=1&b=<x>" || !p.DonateURLManual {
		t.Errorf("profile %+v", p)
	}
	w.press(owner, data("link", id))
	w.want("a=1&amp;b=&lt;x&gt;")
	w.press(owner, w.button("Удалить ссылку"))
	if w.profile(id).DonateURL != "" {
		t.Error("the link was not deleted")
	}

	w.press(admin, data("text", id))
	w.text(admin, sqlText)
	if w.profile(id).PostTemplate != sqlText {
		t.Error("the text must be saved as is")
	}
	w.templates = &domain.TemplateError{Problem: domain.TemplateUnknownVariable, Detail: "{<b>}"}
	w.press(admin, data("text", id))
	w.text(admin, "{<b>}")
	w.want("Нет такой переменной", "{&lt;b&gt;}", "Прежний текст сохранён")
	w.templates = nil
	w.text(admin, "second try") // the bot is still waiting
	if w.profile(id).PostTemplate != "second try" {
		t.Error("the input was lost")
	}
	w.press(admin, data("textdef", id))
	if w.profile(id).PostTemplate != domain.DefaultPostTemplate {
		t.Error("the text was not reset")
	}

	w.press(admin, data("img", id))
	w.text(admin, "not a photo")
	w.want("Это не фото")
	w.message(admin, func(m *models.Message) {
		m.Photo = []models.PhotoSize{{FileID: "small", Width: 1, Height: 1}, {FileID: "big", Width: 9, Height: 9}}
	})
	if w.profile(id).CustomImageFileID != "big" {
		t.Error("the picture was not saved")
	}
	w.press(admin, data("imgdef", id))
	if w.profile(id).CustomImageFileID != "" {
		t.Error("the picture was not reset")
	}

	w.press(admin, data("text", id))
	w.press(admin, data("home", id)) // any button cancels the input
	w.text(admin, "late")
	if w.profile(id).PostTemplate != domain.DefaultPostTemplate {
		t.Error("the input was not cancelled")
	}
}

// FR-12: a setting is saved, but the post is not updated.
func TestPostFailureIsReported(t *testing.T) {
	for err, text := range map[error]string{domain.ErrTemporary: "попробует", domain.ErrNoRights: "нет прав", domain.ErrRejected: "не принял"} {
		w := newWorld(t)
		id := w.ready()
		w.must(w.store.SetEnabled(t.Context(), id, true))
		w.postErr = err
		w.press(admin, data("text", id))
		w.text(admin, "new")
		w.want("Текст поста сохранён", text)
		w.press(admin, data("off", id))
		w.want("Бот выключен", text)
		if p := w.profile(id); p.PostTemplate != "new" || p.Enabled {
			t.Errorf("profile %+v", p)
		}
	}
}

func TestChannelChoice(t *testing.T) {
	share := func(w *world, id int64) {
		w.message(owner, func(m *models.Message) {
			m.ChatShared = &models.ChatShared{RequestID: int(id), ChatID: -7, Title: "New"}
		})
	}
	for name, edit := range map[string]func(*world){
		"user is not an administrator": func(w *world) { w.user = domain.ChatMember{} },
		"bot has no rights":            func(w *world) { w.bot.CanDelete = false },
		"bot is not in the channel":    func(w *world) { w.botErr = domain.ErrNoRights },
		"telegram is unavailable":      func(w *world) { w.botErr = domain.ErrTemporary },
	} {
		w := newWorld(t)
		id := w.ready()
		edit(w)
		share(w, id)
		if w.profile(id).TelegramChannelID != channel {
			t.Errorf("%s: the channel was changed", name)
		}
	}
	w := newWorld(t)
	id := w.ready()
	share(w, id)
	if w.profile(id).TelegramChannelID != -7 || !slices.Equal(w.posts, []string{"change"}) {
		t.Errorf("posts %v", w.posts)
	}
	w.press(owner, data("ch", id))
	w.text(owner, "Отмена")
	w.want("my_channel")
}

func TestInvites(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.press(owner, data("inv", id))
	code := regexp.MustCompile(`https://t\.me/example_bot\?start=(i_[\w-]{43})`).FindStringSubmatch(w.last.msg.HTML)
	if code == nil {
		t.Fatalf("no link in %s", w.last.msg.HTML)
	}
	w.text(stranger, "/start "+sqlText)
	w.want("Привет")
	w.text(stranger, "/start "+code[1])
	w.want("Приглашение принято", "my_channel")
	if role, _ := w.store.Role(t.Context(), id, stranger); role != domain.RoleAdmin {
		t.Errorf("role %q", role)
	}
	w.text(104, "/start "+code[1])
	w.want("Приглашение не действует")
	w.press(owner, data("inv", id))
	old := regexp.MustCompile(`start=(i_[\w-]{43})`).FindStringSubmatch(w.last.msg.HTML)[1]
	w.now = w.now.Add(25 * time.Hour)
	w.text(104, "/start "+old)
	w.want("Приглашение устарело")
}

func TestAdmins(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.press(owner, data("adm", id))
	w.want("Owner — владелец", "&lt;i&gt;Admin")
	w.press(owner, w.button("👑"))
	w.press(owner, w.button("Да, передать"))
	w.want("Вы остались администратором")
	if role, _ := w.store.Role(t.Context(), id, admin); role != domain.RoleOwner {
		t.Error("not transferred")
	}
	if !slices.ContainsFunc(w.all, func(s sent) bool {
		return s.chat == admin && strings.Contains(s.msg.HTML, "Теперь вы владелец")
	}) {
		t.Error("the new owner was not told")
	}
	w.press(admin, data("rm", id, owner))
	w.press(admin, w.button("Да, удалить"))
	if _, err := w.store.Role(t.Context(), id, owner); !errors.Is(err, domain.ErrNotFound) {
		t.Error("not removed")
	}
}

func TestLimitsAreExplained(t *testing.T) {
	w := newWorld(t)
	w.press(owner, "new")
	w.press(owner, "new")
	w.press(owner, "new")
	if len(w.alerts) != 1 || !strings.Contains(w.alerts[0], "максимум") {
		t.Errorf("alerts %v", w.alerts)
	}
	w.must(w.store.SetAppState(t.Context(), domain.StateRegistrationClosed, "1"))
	w.press(stranger, "new")
	if len(w.alerts) != 1 || !strings.Contains(w.alerts[0], "не принимаются") {
		t.Errorf("alerts %v", w.alerts)
	}
	w.press(owner, "list")
	w.want("Ваши профили")
}

func TestDeleteProfile(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.connect(id)
	w.press(owner, data("del", id))
	w.press(owner, w.button("Да, удалить"))
	w.want("удалён", "Привет")
	if _, err := w.store.Profile(t.Context(), id); !errors.Is(err, domain.ErrNotFound) {
		t.Error("not deleted")
	}
	id = w.ready()
	w.connect(id)
	w.notRemoved, w.disconnect = true, domain.ErrTemporary
	w.press(owner, data("dely", id))
	w.want("удалите его вручную", "Отключите приложение")
}

func TestHomeProblems(t *testing.T) {
	for name, tc := range map[string]struct {
		edit         func(*world, int64)
		text, button string
		everyone     bool
	}{
		"blocked": {func(w *world, id int64) { w.must(w.store.SetBlocked(w.t.Context(), id, true)) }, "заблокирован", "", true},
		"rights":  {func(w *world, id int64) { _, err := w.store.SetChannelOK(w.t.Context(), id, false); w.must(err) }, "нет прав", "Проверить права", true},
		"donatty": {func(w *world, id int64) {
			w.connect(id)
			_, err := w.store.RequireDonattyReconnect(w.t.Context(), id)
			w.must(err)
		}, "отключился", "Переподключить", false},
		"sends": {func(w *world, id int64) {
			w.must(w.store.SaveStreamState(w.t.Context(), domain.StreamState{ProfileID: id, IsLive: true, SendAttempts: 2}))
		}, "дважды", "Опубликовать", false},
		"no issue": {func(w *world, id int64) {
			w.must(w.store.SaveStreamState(w.t.Context(), domain.StreamState{ProfileID: id, IsLive: true, StartedAt: w.now.Add(-80 * time.Minute)}))
		}, "идёт 1 ч 20 мин", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			id := w.ready()
			w.must(w.store.SetEnabled(w.t.Context(), id, true))
			tc.edit(w, id)
			w.press(owner, data("home", id))
			w.want(tc.text, "«Мой &lt;канал&gt;»")
			if tc.button != "" {
				w.button(tc.button)
			}
			w.press(admin, data("home", id))
			w.want(tc.text)
			if tc.button != "" && w.hasButton(tc.button) != tc.everyone {
				t.Errorf("the administrator sees the button: %v", !tc.everyone)
			}
		})
	}
	w := newWorld(t)
	id := w.ready()
	w.press(owner, data("again", id))
	w.want("Пробую")
	w.again = domain.ErrNotFound
	w.press(owner, data("again", id))
	w.want("нечего")
	w.press(owner, data("chk", id))
	w.bot = domain.ChatMember{}
	w.press(owner, data("chk", id))
	w.want("не хватает прав")
	if !slices.Contains(w.posts, fmt.Sprint("rights ", channel, " true")) || !slices.Contains(w.posts, fmt.Sprint("rights ", channel, " false")) {
		t.Errorf("posts %v", w.posts)
	}
}

func TestTwitchLogin(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	other := domain.TwitchUser{ID: "20", Login: "other"}
	w.must(w.TwitchConnected(t.Context(), w.login(id, domain.ProviderTwitch), other))
	if w.profile(id).TwitchLogin != "other" || !slices.Equal(w.posts, []string{"change"}) {
		t.Errorf("posts %v", w.posts)
	}
	w.must(w.TwitchConnected(t.Context(), w.login(id, domain.ProviderTwitch), other))
	if !slices.Equal(w.posts, []string{"change", "refresh"}) {
		t.Errorf("the same channel must keep the post: %v", w.posts)
	}
	login := w.login(id, domain.ProviderTwitch)
	login.TelegramID = admin
	if err := w.TwitchConnected(t.Context(), login, domain.TwitchUser{ID: "30"}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("got %v", err)
	}
}

func TestDonattyLogin(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	id := w.ready()
	w.connect(id)
	account := domain.DonattyAccount{DisplayName: "<u>Acc", DonatePageURL: "https://example.com/page"}
	login := w.login(id, domain.ProviderDonatty)

	w.must(w.store.SetDonateURL(ctx, id, "https://example.com/manual", true))
	w.must(w.DonattyConnected(ctx, login, account)) // FR-18
	w.want("Заменить её", "&lt;u&gt;Acc")
	if w.profile(id).DonateURL != "https://example.com/manual" {
		t.Error("replaced without asking")
	}
	w.press(owner, w.button("Заменить"))
	if p := w.profile(id); p.DonateURL != account.DonatePageURL || p.DonateURLManual {
		t.Errorf("profile %+v", p)
	}
	account.DonatePageURL = "https://example.com/new"
	w.must(w.DonattyConnected(ctx, login, account))
	if w.hasButton("Заменить") || w.profile(id).DonateURL != account.DonatePageURL {
		t.Error("a link from Donatty must be updated silently")
	}
	for reason, text := range map[domain.LoginFailure]string{
		domain.LoginDenied: "лимит", domain.LoginLimit: "лимит", domain.LoginAccountUsed: "другому профилю",
		domain.LoginUnavailable: "недоступен", domain.LoginInvalid: "не подтвердил",
	} {
		w.LoginFailed(ctx, login, reason)
		w.want(text)
		w.button("Повторить")
		w.button("вручную")
	}

	w.press(owner, data("don", id))
	w.want("&lt;u&gt;Acc")
	w.press(owner, w.button("Отключить"))
	w.press(owner, w.button("Да, отключить"))
	w.want("Donatty отключён")
	if w.profile(id).DonateURL == "" {
		t.Error("the link must stay")
	}

	// The profile was transferred during the sign-in.
	w.connect(id)
	login.TelegramID = admin
	if err := w.DonattyConnected(ctx, login, account); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("got %v", err)
	}
	if _, err := w.store.DonattyConnection(ctx, id); !errors.Is(err, domain.ErrNotFound) {
		t.Error("access of a former owner was kept")
	}

	second := w.ready()
	w.connect(second)
	w.press(owner, data("don", id))
	w.want("лимит подключений")
}

func TestNotify(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	id := w.ready()
	for notice, text := range noticeTexts {
		w.all = nil
		w.must(w.Notify(ctx, id, notice))
		if want := 1 + map[bool]int{true: 1}[text.everyone]; len(w.all) != want {
			t.Errorf("%s: %d messages, want %d", notice, len(w.all), want)
		}
		if text.button != "" {
			cmd, ok := parseData(w.button(text.button))
			if _, known := actions[cmd.action]; !ok || !known {
				t.Errorf("%s: dead button", notice)
			}
		}
	}
	w.sendErr[owner] = domain.ErrTemporary
	w.must(w.Notify(ctx, id, domain.NoticeRightsLost)) // the administrator knows
	if err := w.Notify(ctx, id, domain.NoticeDonattyLost); !errors.Is(err, domain.ErrTemporary) {
		t.Errorf("must be repeated: %v", err)
	}
	w.sendErr[owner] = domain.ErrUserUnreachable
	w.must(w.Notify(ctx, id, domain.NoticeDonattyLost))
	delete(w.sendErr, owner)
	w.all = nil
	w.must(w.Notify(ctx, id, domain.NoticeDonattyLost))
	if len(w.all) != 0 {
		t.Error("a user who blocked the bot is written to")
	}
	w.text(owner, "/start")
	if u, _ := w.store.User(ctx, owner); !u.Reachable {
		t.Error("/start must allow messages again")
	}
	w.must(w.Notify(ctx, 999, domain.NoticeBlocked))
	if err := w.Notify(ctx, id, "nope"); err == nil {
		t.Error("an unknown notice was accepted")
	}
}

func TestChatMemberUpdates(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	update := func(chat models.Chat, m models.ChatMember) {
		w.HandleUpdate(t.Context(), &models.Update{MyChatMember: &models.ChatMemberUpdated{Chat: chat, NewChatMember: m}})
	}
	ch := models.Chat{ID: channel, Type: models.ChatTypeChannel}
	rights := &models.ChatMemberAdministrator{CanPostMessages: true, CanEditMessages: true}
	update(ch, models.ChatMember{Type: models.ChatMemberTypeAdministrator, Administrator: rights})
	rights.CanDeleteMessages = true
	update(ch, models.ChatMember{Type: models.ChatMemberTypeAdministrator, Administrator: rights})
	update(ch, models.ChatMember{Type: models.ChatMemberTypeBanned})
	if got := strings.Join(w.posts, ","); got != fmt.Sprintf("rights %d false,rights %[1]d true,rights %[1]d false", channel) {
		t.Errorf("posts %s", got)
	}
	update(models.Chat{ID: owner, Type: models.ChatTypePrivate}, models.ChatMember{Type: models.ChatMemberTypeBanned})
	if u, _ := w.store.User(t.Context(), owner); u.Reachable {
		t.Error("the user must be unreachable")
	}
	_ = id
}

func TestRateLimit(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	step := func() { w.press(admin, data("home", id)); w.now = w.now.Add(-time.Second) }
	for range 30 {
		step()
	}
	if len(w.all) > actionBurst+1 || w.answers > actionBurst+2 {
		t.Errorf("%d screens, %d answers", len(w.all), w.answers)
	}
	n := len(w.all)
	w.press(owner, data("home", id)) // others are not affected
	w.now = w.now.Add(3 * time.Second)
	w.press(admin, data("home", id))
	if len(w.all) != n+2 {
		t.Error("the limit must recover")
	}
}

func TestMenuStaysOneMessage(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.press(owner, data("text", id))
	if w.last.id != 500 {
		t.Error("the message must be edited")
	}
	w.text(owner, "new text")
	if w.last.id == 500 || !slices.Contains(w.deleted, 500) {
		t.Error("the menu must move below the text")
	}
	w.editErr = domain.ErrPostNotFound
	w.press(owner, data("home", id))
	w.want("my_channel")
	if w.last.id == 500 {
		t.Error("a lost menu must be sent again")
	}
	// Groups and channels are ignored.
	n := len(w.all)
	w.message(owner, func(m *models.Message) { m.Text, m.Chat.Type = "/start", models.ChatTypeGroup })
	if len(w.all) != n {
		t.Error("the bot answered in a group")
	}
}

// Section 9.5: no names, texts and links in logs.
func TestLogsHaveNoPersonalData(t *testing.T) {
	w := newWorld(t)
	id := w.ready()
	w.press(owner, data("tw", id))
	link := w.button("Войти")
	w.press(owner, data("text", id))
	w.text(owner, "private text")
	w.press(stranger, data("home", id))
	w.sendErr[owner] = domain.ErrTemporary
	w.text(owner, "private text")
	for _, s := range []string{"Name", "private text", link, "my_channel", "101", "103"} {
		if strings.Contains(w.logs.String(), s) {
			t.Errorf("%q is in the logs:\n%s", s, w.logs.String())
		}
	}
}

// Every button must lead somewhere and fit the limits of Telegram.
func TestScreensAreConsistent(t *testing.T) {
	w := newWorld(t)
	w.operator = owner
	id := w.ready()
	w.connect(id)
	seen := map[string]bool{}
	queue := []string{data("home", id), "list"}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		if seen[d] || strings.HasPrefix(d, domain.OperatorPrefix) || slices.Contains([]string{"new", data("dely", id), data("owny", id, admin), data("rmy", id, admin)}, d) {
			continue
		}
		seen[d] = true
		w.last = sent{}
		w.press(owner, d)
		if w.last.msg.HTML == "" || len(w.alerts) != 0 {
			t.Errorf("%s: no screen, alerts %v", d, w.alerts)
		}
		if n := len([]rune(w.last.msg.HTML)); n > 4096 {
			t.Errorf("%s: %d characters", d, n)
		}
		for _, row := range w.last.msg.Keyboard {
			for _, b := range row {
				if (b.Data == "") == (b.URL == "") || len(b.Data) > 64 || b.Text == "" {
					t.Errorf("%s: bad button %+v", d, b)
				}
				if b.Data != "" {
					queue = append(queue, b.Data)
				}
			}
		}
	}
	if len(seen) < 25 {
		t.Errorf("only %d screens were reached", len(seen))
	}
}

func FuzzParseData(f *testing.F) {
	for _, s := range []string{"home:1", "rm:1:2", "list", "o:home", sqlText, "::", "a:999999999999999999"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		cmd, ok := parseData(s)
		if ok && (cmd.profileID < 0 || cmd.arg < 0 || cmd.action == "") {
			t.Errorf("%q: %+v", s, cmd)
		}
	})
}

func FuzzStart(f *testing.F) {
	for _, s := range []string{"/start", "/start i_" + strings.Repeat("a", 43), "/start " + sqlText, "/startx"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if code, ok := parseInvite(s); ok && !regexp.MustCompile(`^[\w-]{43}$`).MatchString(code) {
			t.Errorf("%q: %q", s, code)
		}
	})
}

func FuzzDonateURL(f *testing.F) {
	for _, s := range []string{"https://example.com", "javascript:x", "https://a@b.c", "https://example.com:443/ы"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if validDonateURL(s) && (!strings.HasPrefix(strings.ToLower(s), "https://") || len(s) > maxURLLen) {
			t.Errorf("accepted %q", s)
		}
	})
}
