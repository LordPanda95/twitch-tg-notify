package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/storage"
)

const (
	operator = int64(900)
	stranger = int64(901)
	owner    = int64(101)
	sqlText  = "' OR 1=1 --"
)

type sent struct {
	chat int64
	msg  domain.Message
}

// world is a panel with a real database and fake services.
type world struct {
	*Jobs
	*storage.Store
	t      *testing.T
	now    time.Time
	logs   bytes.Buffer
	health *Health

	last    sent
	all     []sent
	sendErr map[int64]error
	block   chan struct{} // stops messages to users until closed
	alerts  []string

	posts     []string
	postErr   error
	notices   []string
	noticeErr error
	journaled []string
	backups   int
	backupErr error
	free      uint64
	jobErr    error
	jobsDone  []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, now: time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC), sendErr: map[int64]error{}, free: 10 << 30}
	clock := func() time.Time { return w.now }
	dir := t.TempDir()
	var err error
	w.Store, err = storage.Open(t.Context(), storage.Options{Path: filepath.Join(dir, "bot.db"), BackupDir: filepath.Join(dir, "b"), Key: bytes.Repeat([]byte{1}, 32), Now: clock})
	w.must(err)
	t.Cleanup(func() { _ = w.Close() })
	w.health = NewHealth(clock)
	panel := New(Options{
		OperatorID: operator, Messenger: messenger{world: w}, Posts: posts{w}, Store: w, Profiles: w.Store, Members: w.Store,
		Connections: w.Store, States: w.Store, Notifier: notifier{w}, Backup: w, Health: w.health,
		Version: "v1<b>", DonattyLimit: 10, Timezone: time.FixedZone("MSK", 3*60*60), Logger: slog.New(slog.NewTextHandler(&w.logs, nil)), Now: clock,
	})
	t.Cleanup(panel.Close)
	w.Jobs = NewJobs(panel, JobOptions{Donatty: donatty{w}, Logins: w.Store, FreeSpace: func() (uint64, error) { return w.free, nil }})
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) LogOperatorAction(ctx context.Context, a domain.OperatorAction) error {
	w.journaled = append(w.journaled, fmt.Sprintf("%s %d %s", a.Action, a.ProfileID, a.Details))
	return w.Store.LogOperatorAction(ctx, a)
}

func (w *world) Backup(ctx context.Context) error {
	w.backups++
	if w.backupErr != nil {
		return w.backupErr
	}
	return w.Store.Backup(ctx)
}

type messenger struct {
	domain.Messenger
	*world
}

func (m messenger) Send(ctx context.Context, chat int64, msg domain.Message) (int64, error) {
	if m.block != nil && chat != operator {
		select {
		case <-m.block:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if err := m.sendErr[chat]; err != nil {
		return 0, err
	}
	m.last = sent{chat, msg}
	m.all = append(m.all, m.last)
	return 1, nil
}

func (m messenger) Edit(_ context.Context, chat, _ int64, msg domain.Message) error {
	m.last = sent{chat, msg}
	m.all = append(m.all, m.last)
	return nil
}

func (m messenger) AnswerCallback(_ context.Context, _, text string, _ bool) error {
	if text != "" {
		m.alerts = append(m.alerts, text)
	}
	return nil
}

type posts struct{ *world }

func (p posts) note(s string, id int64) error {
	p.posts = append(p.posts, fmt.Sprintf("%s %d", s, id))
	return p.postErr
}
func (p posts) Refresh(_ context.Context, id int64) error      { return p.note("refresh", id) }
func (p posts) TakeDown(_ context.Context, id int64) error     { return p.note("takedown", id) }
func (p posts) PublishAgain(_ context.Context, id int64) error { return p.note("again", id) }
func (p posts) ChannelRightsChanged(context.Context, int64, bool) error {
	return nil
}

func (p posts) Change(ctx context.Context, id int64, mutate func(context.Context) error) error {
	if err := mutate(ctx); err != nil {
		return err
	}
	return p.note("change", id)
}

func (p posts) Delete(ctx context.Context, id int64, erase func(context.Context) error) (bool, error) {
	_ = p.note("delete", id)
	return true, erase(ctx)
}

type notifier struct{ *world }

func (n notifier) Notify(_ context.Context, id int64, notice domain.Notice) error {
	n.notices = append(n.notices, fmt.Sprintf("%s %d", notice, id))
	return n.noticeErr
}

type donatty struct{ *world }

func (d donatty) Recover(context.Context) error {
	d.jobsDone = append(d.jobsDone, "recover")
	return d.jobErr
}

func (d donatty) RefreshStale(context.Context) error {
	d.jobsDone = append(d.jobsDone, "stale")
	return d.jobErr
}

func (d donatty) Disconnect(ctx context.Context, id int64) error {
	return d.DeleteDonattyConnection(ctx, id)
}

func (w *world) press(user int64, data string) {
	w.t.Helper()
	w.alerts = nil
	err := w.Press(w.t.Context(), domain.Press{UserID: user, ChatID: user, MessageID: 5, CallbackID: "q", Data: domain.OperatorPrefix + data})
	if err != nil && !errors.Is(err, domain.ErrForbidden) {
		w.t.Fatal(err)
	}
}

func (w *world) text(text string) {
	w.t.Helper()
	handled, err := w.Text(w.t.Context(), domain.Press{UserID: operator, ChatID: operator}, text)
	w.must(err)
	if !handled {
		w.t.Fatal("the text was ignored")
	}
}

func (w *world) want(parts ...string) {
	w.t.Helper()
	for _, p := range parts {
		if !strings.Contains(w.last.msg.HTML, p) {
			w.t.Fatalf("screen has no %q:\n%s", p, w.last.msg.HTML)
		}
	}
}

// button returns the data of a button without the prefix.
func (w *world) button(text string) string {
	w.t.Helper()
	for _, row := range w.last.msg.Keyboard {
		for _, b := range row {
			if strings.Contains(b.Text, text) {
				return strings.TrimPrefix(b.Data, domain.OperatorPrefix)
			}
		}
	}
	w.t.Fatalf("no button %q in %v", text, w.last.msg.Keyboard)
	return ""
}

// add creates a configured profile. An empty login makes a draft.
func (w *world) add(ownerID int64, login string) int64 {
	w.t.Helper()
	ctx := w.t.Context()
	w.must(w.SaveUser(ctx, ownerID, "<b>Owner"))
	p, err := w.CreateProfile(ctx, ownerID, domain.ProfileLimits{Total: 100, PerUser: 100})
	w.must(err)
	if login != "" {
		w.must(w.SetTwitch(ctx, p.ID, domain.TwitchUser{ID: fmt.Sprint(p.ID), Login: login}))
		w.must(w.SetTelegramChannel(ctx, p.ID, -1000000000000-p.ID, "<Channel>"))
		w.must(w.SetEnabled(ctx, p.ID, true))
	}
	return p.ID
}

func (w *world) live(id int64) {
	w.t.Helper()
	st := domain.StreamState{ProfileID: id, IsLive: true, StreamID: "s", StartedAt: w.now, LastPostUpdateAt: w.now.Add(-3 * time.Minute)}
	st.PostChannelID, st.PostMessageID = -1000000000000-id, 7
	w.must(w.SaveStreamState(w.t.Context(), st))
}

// FR-47 and acceptance item 4: nobody else can use the panel.
func TestOnlyOperator(t *testing.T) {
	w := newWorld(t)
	id := w.add(owner, "my_channel")
	w.live(id)
	for _, d := range []string{"home", "list:all:0", "find", "err", "bc", "send:1", "reg", "reg:close", "copy", "ntf", "ntf:off",
		withID("p", id), withID("upd", id), withID("rm", id), withID("rmy", id), withID("bl", id), withID("bly", id), withID("ub", id), withID("msg", id)} {
		for _, user := range []int64{stranger, owner, 0} {
			w.press(user, d)
			if len(w.alerts) != 1 || w.alerts[0] != textForbidden {
				t.Errorf("%s by %d: alerts %v", d, user, w.alerts)
			}
		}
	}
	if handled, err := w.Text(t.Context(), domain.Press{UserID: stranger}, "x"); handled || err != nil {
		t.Errorf("text: %v %v", handled, err)
	}
	if len(w.all)+len(w.posts)+len(w.journaled)+w.backups != 0 {
		t.Errorf("something was done: %v %v %v", w.all, w.posts, w.journaled)
	}
	if New(Options{}).IsOperator(0) {
		t.Error("a panel that is switched off let somebody in")
	}
}

func TestMalformedData(t *testing.T) {
	w := newWorld(t)
	w.add(owner, "my_channel")
	for _, d := range []string{"", "nope", "p", "p:", "p:-1", "p:x", "p:99", "nope:1", "list", "list:all", "list:nope:0", "list:all:-1", "list:all:99999", "list:" + sqlText + ":0",
		"reg:nope", "ntf:nope", "bly:" + sqlText, "send:"} {
		w.press(operator, d)
		if len(w.alerts) != 1 || len(w.all) != 0 {
			t.Errorf("%q: alerts %v", d, w.alerts)
		}
	}
}

func TestHomeAndRegistration(t *testing.T) {
	w := newWorld(t)
	w.live(w.add(owner, "my_channel"))
	w.health.Report(domain.ServiceTwitch, nil)
	w.health.Report(domain.ServiceDonatty, domain.ErrTemporary)
	w.press(operator, "home")
	w.want("Профили: 1 (включено 1, заблокировано 0)", "в эфире: 1", "0 из 10", "Twitch ✅  Telegram —  Donatty ❌", "Копия БД: нет", "v1&lt;b&gt;")
	w.press(operator, w.button("Сделать копию"))
	w.want("Копия готова", "Копия БД: сегодня, 15:00")
	w.backupErr = domain.ErrTemporary
	w.press(operator, "copy")
	if len(w.alerts) != 1 {
		t.Error("a failed copy was not reported")
	}

	w.press(operator, w.button("Регистрация: открыта"))
	if v, _ := w.AppState(t.Context(), domain.StateRegistrationClosed); v != "" {
		t.Error("closed without a confirmation")
	}
	w.press(operator, w.button("Да, закрыть"))
	if _, err := w.CreateProfile(t.Context(), owner, domain.ProfileLimits{Total: 9, PerUser: 9}); !errors.Is(err, domain.ErrRegistrationClosed) {
		t.Errorf("got %v", err)
	}
	w.press(operator, w.button("Регистрация: закрыта"))
	w.press(operator, w.button("Да, открыть"))
	w.add(owner, "")
	if want := []string{"close_registration 0 ", "open_registration 0 "}; !slices.Equal(w.journaled, want) {
		t.Errorf("journal %q", w.journaled)
	}
}

func TestListAndSearch(t *testing.T) {
	w := newWorld(t)
	for i := range 12 {
		w.add(owner, fmt.Sprintf("channel_%02d", i))
	}
	draft := w.add(owner, "")
	w.live(1)
	w.must(w.SetBlocked(t.Context(), 2, true))
	w.must(w.RecordProfileError(t.Context(), 3, "post_update_failed"))
	w.press(operator, "list:all:0")
	w.want("Найдено: 13", "страница 1 из 2")
	w.button("🔴 channel_00")
	w.button("⛔ channel_01")
	w.press(operator, w.button("›"))
	w.want("страница 2 из 2")
	w.button(fmt.Sprintf("⏸ Новый профиль №%d", draft))
	w.press(operator, w.button("‹"))
	for _, f := range []string{"В эфире", "С ошибками", "Блок"} {
		w.press(operator, w.button(f))
		w.want("Найдено: 1")
	}
	search := func(text string, found int) {
		t.Helper()
		w.press(operator, "find")
		w.text(text)
		w.want(fmt.Sprintf("Найдено: %d", found))
	}
	search("CHANNEL_0", 10)
	search("channel_11", 1)
	for _, s := range []string{sqlText, "%", `"; DROP TABLE profiles; --`, `\`, "<b>", strings.Repeat("я", 5000)} {
		search(s, 0)
	}
	w.press(operator, "list:all:0")
	w.want("Найдено: 13")
}

func TestCard(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	id := w.add(owner, "my_channel")
	w.must(w.SetDonateURL(ctx, id, "https://example.com/private", true))
	w.must(w.SetPostTemplate(ctx, id, "private template"))
	w.must(w.SaveDonattyConnection(ctx, domain.DonattyConnection{ProfileID: id, Account: domain.DonattyAccount{StreamerID: "s", DisplayName: "n"},
		Tokens: domain.DonattyTokens{Access: "secret-a", Refresh: "secret-r", AccessExpiresAt: w.now, RefreshedAt: w.now}}, 0))
	w.press(operator, withID("p", id))
	w.want("my_channel", "включён", "«&lt;Channel&gt;», права есть", "Donatty: подключён", "Владелец: &lt;b&gt;Owner", "Пост: нет", "Последняя ошибка: нет")
	for _, s := range []string{"private", "secret"} { // FR-49
		if strings.Contains(w.last.msg.HTML, s) {
			t.Errorf("the card shows %q", s)
		}
	}
	w.live(id)
	w.must(w.RecordProfileError(ctx, id, "post_update_failed"))
	w.press(operator, withID("p", id))
	w.want("в эфире", "обновлён 3 мин назад", "пост не обновлён, сегодня, 15:00")
	w.press(operator, w.button("Обновить пост"))
	w.want("Пост обновлён")
	w.press(operator, w.button("Убрать пост"))
	if slices.Contains(w.posts, fmt.Sprint("takedown ", id)) {
		t.Error("removed without a confirmation")
	}
	w.press(operator, w.button("Да, убрать"))
	w.want("Пост убран")
	w.postErr = domain.ErrTemporary
	w.press(operator, withID("rmy", id))
	w.want("не выполнил запрос")
	if len(w.journaled) != 2 {
		t.Errorf("journal %q", w.journaled)
	}

	w.press(operator, "err")
	w.want("my_channel: пост не обновлён")
	w.must(w.SaveUser(ctx, stranger, "s"))
	w.must(w.SetReachable(ctx, owner, false))
	_, err := w.RequireDonattyReconnect(ctx, id)
	w.must(err)
	w.press(operator, withID("p", id))
	w.want("нужно переподключить", "(заблокировал бота)")
}

// FR-48: the settings survive a block.
func TestBlock(t *testing.T) {
	w := newWorld(t)
	id := w.add(owner, "my_channel")
	profile := func() domain.Profile { p, err := w.Profile(t.Context(), id); w.must(err); return p }
	w.press(operator, withID("bl", id))
	if profile().Blocked {
		t.Error("blocked without a confirmation")
	}
	w.press(operator, w.button("Да, заблокировать"))
	w.want("Профиль заблокирован")
	w.press(operator, withID("bly", id)) // a double press
	if p := profile(); !p.Blocked || !p.Enabled {
		t.Errorf("profile %+v", p)
	}
	w.noticeErr, w.postErr = domain.ErrTemporary, domain.ErrTemporary
	w.press(operator, w.button("Разблокировать"))
	w.want("Профиль разблокирован", "Сообщить владельцу не удалось")
	if p := profile(); p.Blocked || !p.Enabled {
		t.Errorf("profile %+v", p)
	}
	if want := []string{fmt.Sprintf("blocked %d", id), fmt.Sprintf("unblocked %d", id)}; !slices.Equal(w.notices, want) {
		t.Errorf("notices %q", w.notices)
	}
	if len(w.journaled) != 2 || len(w.posts) != 2 {
		t.Errorf("journal %q, posts %q", w.journaled, w.posts)
	}
}

func TestMessageOwner(t *testing.T) {
	w := newWorld(t)
	id := w.add(owner, "my_channel")
	write := func() {
		w.press(operator, withID("msg", id))
		w.text("Привет <b>")
		w.want("Отправить владельцу?", "Привет &lt;b&gt;")
		w.press(operator, w.button("Да, отправить"))
	}
	write()
	w.want("Сообщение отправлено")
	if !slices.ContainsFunc(w.all, func(s sent) bool { return s.chat == owner && strings.Contains(s.msg.HTML, "Привет &lt;b&gt;") }) {
		t.Error("not delivered")
	}
	w.sendErr[owner] = domain.ErrTemporary
	write()
	w.want("не подтвердил")
	w.sendErr[owner] = domain.ErrUserUnreachable
	write()
	w.want("заблокировал бота")
	if u, _ := w.User(t.Context(), owner); u.Reachable {
		t.Error("the user must be unreachable")
	}
	w.press(operator, withID("msg", id))
	w.Reset(operator)
	if handled, _ := w.Text(t.Context(), domain.Press{UserID: operator}, "late"); handled {
		t.Error("the input was not cancelled")
	}
}

// FR-50.
func TestBroadcast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.add(owner, "one")
		w.add(owner, "two") // one owner gets one message
		w.add(102, "three")
		w.add(103, "four")
		w.sendErr[103] = domain.ErrUserUnreachable
		w.press(operator, "bc")
		w.text(strings.Repeat("я", maxTextLen+1))
		w.want("Текст длиннее")
		w.text("first")
		old := w.button("Да, отправить")
		w.press(operator, "bc")
		w.text("second <i>")
		w.want("получателей: 3", "second &lt;i&gt;")
		send := w.button("Да, отправить")
		w.press(operator, old) // a button under the previous text
		if len(w.alerts) != 1 {
			t.Error("a stale confirmation was accepted")
		}
		w.block = make(chan struct{})
		w.press(operator, send)
		w.want("Рассылка началась")
		w.press(operator, send)
		if len(w.alerts) != 1 {
			t.Error("sent twice")
		}
		w.press(operator, "bc")
		w.text("third")
		w.press(operator, w.button("Да, отправить"))
		if len(w.alerts) != 1 || !strings.Contains(w.alerts[0], "ещё идёт") {
			t.Errorf("alerts %v", w.alerts)
		}
		w.all = nil
		close(w.block)
		synctest.Wait()
		if len(w.all) != 3 {
			t.Errorf("%d messages", len(w.all))
		}
		w.want("доставлено 2 из 3")
		if want := []string{"broadcast 0 recipients: 3"}; !slices.Equal(w.journaled, want) {
			t.Errorf("journal %q", w.journaled)
		}
		if strings.Contains(w.logs.String(), "second") {
			t.Error("the text is in the logs")
		}

		// Stopping interrupts a broadcast.
		w.block = make(chan struct{})
		w.press(operator, "bc")
		w.text("fourth")
		w.press(operator, w.button("Да, отправить"))
		w.Panel.Close()
		w.want("доставлено 0 из 2")
	})
}

func TestNewProfileNotice(t *testing.T) {
	w := newWorld(t)
	w.ProfileCreated(t.Context(), 7)
	w.want("Новый профиль №7")
	w.press(operator, "ntf")
	w.press(operator, w.button("вкл"))
	n := len(w.all)
	w.ProfileCreated(t.Context(), 8)
	if len(w.all) != n {
		t.Error("the notice is switched off")
	}
	w.press(operator, w.button("выкл"))
	w.ProfileCreated(t.Context(), 9)
	w.want("№9")
}

// FR-53: ten minutes of failures, one message, then the recovery.
func TestHealthAlerts(t *testing.T) {
	w := newWorld(t)
	w.must(w.Store.Backup(t.Context()))
	tick := func(d time.Duration, want int) {
		t.Helper()
		w.now = w.now.Add(d)
		w.all = nil
		w.tick(t.Context())
		if len(w.all) != want {
			t.Fatalf("%d messages, want %d: %v", len(w.all), want, w.all)
		}
	}
	fail := domain.ErrTemporary
	w.health.Report(domain.ServiceTwitch, fail)
	tick(9*time.Minute, 0)
	w.health.Report(domain.ServiceTwitch, fail)
	w.sendErr[operator] = fail
	tick(time.Minute, 0)
	delete(w.sendErr, operator)
	tick(time.Minute, 1) // repeated until delivered
	w.want("Twitch недоступен уже 11 мин")
	tick(time.Hour, 0)
	w.health.Report(domain.ServiceTwitch, nil)
	tick(0, 1)
	w.want("снова работает", "71 мин")
	tick(time.Minute, 0)

	w.health.Report(domain.ServiceDonatty, fail) // a short failure is not news
	w.now = w.now.Add(5 * time.Minute)
	w.health.Report(domain.ServiceDonatty, nil)
	tick(time.Hour, 0)

	w.health.Report(domain.ServiceTelegram, fail)
	tick(20*time.Minute, 0) // there is no way to tell
	w.health.Report(domain.ServiceTelegram, nil)
	tick(0, 1)
	w.want("Telegram снова работает")
	w.health.Report("nope", fail)
}

func TestDailyBackup(t *testing.T) {
	w := newWorld(t)
	at := func(day, hour, minute, want int) {
		t.Helper()
		w.now = time.Date(2026, 3, day, hour-3, minute, 0, 0, time.UTC) // Moscow time
		w.tick(t.Context())
		if w.backups != want {
			t.Fatalf("%d %d:%d: %d copies, want %d", day, hour, minute, w.backups, want)
		}
	}
	at(10, 12, 0, 1) // the bot has never made one
	at(11, 3, 59, 1)
	at(11, 4, 0, 2)
	at(11, 4, 1, 2)
	w.backupErr = domain.ErrTemporary
	w.all = nil
	at(12, 4, 0, 3)
	at(12, 4, 30, 3)
	at(12, 5, 0, 4)
	if len(w.all) != 1 {
		t.Errorf("%d alerts", len(w.all))
	}
	w.backupErr = nil
	at(12, 6, 0, 5)
	at(12, 7, 0, 5)
}

func TestSpaceAndLimitAlerts(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	count := func(text string) (n int) {
		for _, s := range w.all {
			if strings.Contains(s.msg.HTML, text) {
				n++
			}
		}
		return n
	}
	for i := range 8 {
		id := w.add(owner, fmt.Sprintf("c%d", i))
		w.must(w.SaveDonattyConnection(ctx, domain.DonattyConnection{ProfileID: id, Account: domain.DonattyAccount{StreamerID: fmt.Sprint(i)},
			Tokens: domain.DonattyTokens{Access: "a", Refresh: "r", AccessExpiresAt: w.now, RefreshedAt: w.now}}, 0))
	}
	w.free = 500 << 20
	w.jobErr = errors.New("job is broken")
	for range 3 {
		w.tick(ctx)
		w.now = w.now.Add(time.Hour)
	}
	if count("осталось 500 МБ") != 1 || count("8 из 10") != 1 {
		t.Errorf("messages %v", w.all)
	}
	w.free = 2 << 30
	w.tick(ctx)
	w.now = w.now.Add(time.Hour)
	w.free = 100 << 20
	w.tick(ctx)
	if count("осталось 100 МБ") != 1 {
		t.Error("a new problem must be reported")
	}
	if !strings.Contains(w.logs.String(), "job_failed") {
		t.Error("a failed job was not logged")
	}
}

func TestOldErrorsAreDeleted(t *testing.T) {
	w := newWorld(t)
	id := w.add(owner, "my_channel")
	w.must(w.RecordProfileError(t.Context(), id, "post_update_failed"))
	w.now = w.now.Add(8 * 24 * time.Hour)
	w.tick(t.Context())
	if _, err := w.LastProfileError(t.Context(), id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("got %v", err)
	}
}

// FR-5: a warning three days before, then deletion.
func TestDrafts(t *testing.T) {
	w := newWorld(t)
	const day = 24 * time.Hour
	draft, touched := w.add(owner, ""), w.add(102, "")
	w.add(103, "my_channel")
	exists := func(id int64) bool { _, err := w.Profile(t.Context(), id); return err == nil }
	pass := func(d time.Duration) { w.now = w.now.Add(d); w.tick(t.Context()) }
	pass(176 * day)
	if len(w.notices) != 0 {
		t.Fatalf("too early: %v", w.notices)
	}
	w.noticeErr = domain.ErrTemporary
	pass(day)
	w.notices, w.noticeErr = nil, nil
	pass(day) // the warning was late, so is the deletion
	if len(w.notices) != 2 {
		t.Fatalf("notices %v", w.notices)
	}
	w.must(w.SetPostTemplate(t.Context(), touched, "x"))
	pass(2 * day)
	if !exists(draft) {
		t.Fatal("deleted less than three days after the warning")
	}
	pass(day)
	if exists(draft) || !exists(touched) || len(w.notices) != 2 {
		t.Errorf("draft %v, touched %v, notices %v", exists(draft), exists(touched), w.notices)
	}
}

func TestRunStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- w.Run(ctx) }()
		<-time.After(150 * time.Second)
		cancel()
		w.must(<-done)
		n := 0
		for _, j := range w.jobsDone {
			if j == "recover" {
				n++
			}
		}
		if n != 3 {
			t.Errorf("%d runs", n)
		}
	})
}
