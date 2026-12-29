// Package menu is the Telegram interface of the bot: the connection wizard, the
// menu, the help and the checks of access rights.
package menu

import (
	"context"
	"errors"
	"html"
	"log/slog"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	loginTTL  = 30 * time.Minute
	inviteTTL = 24 * time.Hour
	// updateTimeout covers the slowest action, deleting a profile while all
	// services are unavailable.
	updateTimeout = 4 * time.Minute
	maxNameLen    = 64
)

// States is the part of domain.StreamStore used by the menu.
type States interface {
	StreamState(ctx context.Context, profileID int64) (domain.StreamState, error)
}

// Connections is the part of domain.DonattyStore used by the menu.
type Connections interface {
	DonattyConnection(ctx context.Context, profileID int64) (domain.DonattyConnection, error)
	DonattySlotFree(ctx context.Context, profileID int64, limit int) (bool, error)
}

// Options configures the menu. Operator and NewProfiles are optional.
type Options struct {
	Messenger   domain.Messenger
	Publisher   domain.Publisher
	Posts       domain.PostController
	Profiles    domain.ProfileStore
	Members     domain.MemberStore
	Logins      domain.LoginStore
	States      States
	Connections Connections
	Donatty     domain.DonattyAuth
	Operator    domain.OperatorPanel
	NewProfiles domain.NewProfileListener

	PublicURL    string
	Limits       domain.ProfileLimits
	DonattyLimit int
	Logger       *slog.Logger
	Now          func() time.Time
}

// Menu handles updates from Telegram. It implements domain.LoginEvents and
// domain.ProfileNotifier.
type Menu struct {
	opts     Options
	log      *slog.Logger
	sessions *sessions
}

var (
	_ domain.LoginEvents     = (*Menu)(nil)
	_ domain.ProfileNotifier = (*Menu)(nil)
)

// New creates a menu.
func New(opts Options) *Menu {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Operator == nil {
		opts.Operator = noOperator{}
	}
	return &Menu{opts: opts, log: logging.Component(opts.Logger, "menu"), sessions: newSessions(opts.Now)}
}

type noOperator struct{}

func (noOperator) IsOperator(int64) bool                                    { return false }
func (noOperator) Press(context.Context, domain.Press) error                { return domain.ErrForbidden }
func (noOperator) Text(context.Context, domain.Press, string) (bool, error) { return false, nil }
func (noOperator) Reset(int64)                                              {}

// screen is a menu message.
type screen struct {
	html string
	kb   domain.Keyboard
}

// visit is one action of a user.
type visit struct {
	*session
	userID int64
	chatID int64
	// messageID is the message to change, zero means to send a new one.
	messageID  int64
	name       string
	callbackID string
	// note is HTML shown above the screen, alert is a pop-up.
	note  string
	alert string
}

// HandleUpdate processes an update. Updates of one user are processed one by one.
func (m *Menu) HandleUpdate(ctx context.Context, u *models.Update) {
	// A started action is finished when the bot stops.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), updateTimeout)
	defer cancel()
	switch {
	case u.MyChatMember != nil:
		m.chatMember(ctx, u.MyChatMember)
	case u.CallbackQuery != nil:
		m.callback(ctx, u.CallbackQuery)
	case u.Message != nil:
		m.message(ctx, u.Message)
	}
}

// chatMember follows the rights of the bot in channels and users who block it.
func (m *Menu) chatMember(ctx context.Context, u *models.ChatMemberUpdated) {
	var err error
	switch u.Chat.Type {
	case models.ChatTypeChannel:
		a := u.NewChatMember.Administrator
		ok := a != nil && a.CanPostMessages && a.CanEditMessages && a.CanDeleteMessages
		err = m.opts.Posts.ChannelRightsChanged(ctx, u.Chat.ID, ok)
	case models.ChatTypePrivate:
		if u.NewChatMember.Type != models.ChatMemberTypeBanned {
			return // messages are allowed again after /start (6.2)
		}
		if err = m.opts.Members.SetReachable(ctx, u.Chat.ID, false); errors.Is(err, domain.ErrNotFound) {
			err = nil
		}
	}
	if err != nil {
		m.log.WarnContext(ctx, "chat member update failed", logging.Event("chat_member_failed"), logging.Err(err))
	}
}

func (m *Menu) callback(ctx context.Context, q *models.CallbackQuery) {
	v := &visit{userID: q.From.ID, callbackID: q.ID, name: fullName(q.From)}
	switch {
	case q.Message.Message != nil && q.Message.Message.Chat.Type == models.ChatTypePrivate:
		v.chatID, v.messageID = q.Message.Message.Chat.ID, int64(q.Message.Message.ID)
	case q.Message.InaccessibleMessage != nil && q.Message.InaccessibleMessage.Chat.Type == models.ChatTypePrivate:
		v.chatID = q.Message.InaccessibleMessage.Chat.ID // too old to edit
	default:
		return
	}
	allowed, first := m.sessions.allow(v.userID)
	if !allowed {
		if first {
			_ = m.opts.Messenger.AnswerCallback(ctx, v.callbackID, textTooFast, false)
		}
		return
	}
	v.session = m.sessions.open(v.userID)
	defer v.close()
	// Any press cancels an unfinished input.
	v.input = input{}
	m.opts.Operator.Reset(v.userID)
	m.hideKeyboard(ctx, v)

	if strings.HasPrefix(q.Data, domain.OperatorPrefix) {
		m.operatorPress(ctx, v, q.Data)
		return
	}
	s, err := m.press(ctx, v, q.Data)
	m.finish(ctx, v, s, err)
}

func (m *Menu) operatorPress(ctx context.Context, v *visit, data string) {
	if !m.opts.Operator.IsOperator(v.userID) {
		m.log.WarnContext(ctx, "operator panel refused", logging.Event("access_denied"))
		m.finish(ctx, v, screen{}, domain.ErrForbidden)
		return
	}
	v.menuID = v.messageID
	err := m.opts.Operator.Press(ctx, domain.Press{
		UserID: v.userID, ChatID: v.chatID, MessageID: v.messageID, CallbackID: v.callbackID, Data: data,
	})
	if err != nil {
		m.log.WarnContext(ctx, "operator action failed", logging.Event("operator_failed"), logging.Err(err))
	}
}

// finish shows the result of an action. An empty screen leaves the menu as is.
func (m *Menu) finish(ctx context.Context, v *visit, s screen, err error) {
	if err != nil {
		text := errorText(err)
		if text == "" {
			m.log.ErrorContext(ctx, "action failed", logging.Event("menu_failed"), logging.Err(err))
			text = textFailed
		}
		if v.callbackID != "" {
			v.alert = text
		} else {
			v.note = html.EscapeString(text)
			if s.html == "" {
				s = m.start(ctx, v)
			}
		}
	}
	if v.callbackID != "" {
		// The answer fails if the press is too old, that does no harm.
		_ = m.opts.Messenger.AnswerCallback(ctx, v.callbackID, v.alert, v.alert != "")
	}
	if s.html != "" {
		m.show(ctx, v, s)
	}
}

// show changes the menu message or sends a new one and deletes the old one.
func (m *Menu) show(ctx context.Context, v *visit, s screen) {
	msg := domain.Message{HTML: s.html, Keyboard: s.kb}
	if v.note != "" {
		msg.HTML = v.note + "\n\n" + s.html
	}
	if v.messageID != 0 {
		err := m.opts.Messenger.Edit(ctx, v.chatID, v.messageID, msg)
		if err == nil {
			v.menuID = v.messageID
			return
		}
		if !errors.Is(err, domain.ErrPostNotFound) && !errors.Is(err, domain.ErrRejected) {
			m.sendFailed(ctx, v.userID, err)
			return
		}
	}
	id, err := m.opts.Messenger.Send(ctx, v.chatID, msg)
	if err != nil {
		m.sendFailed(ctx, v.userID, err)
		return
	}
	if v.menuID != 0 && v.menuID != id {
		_ = m.opts.Messenger.Delete(ctx, v.chatID, v.menuID) // only tidies up the chat
	}
	v.menuID = id
}

func (m *Menu) sendFailed(ctx context.Context, userID int64, err error) {
	if errors.Is(err, domain.ErrUserUnreachable) {
		if err := m.opts.Members.SetReachable(ctx, userID, false); err == nil || errors.Is(err, domain.ErrNotFound) {
			return
		}
	}
	m.log.WarnContext(ctx, "message was not sent", logging.Event("message_failed"), logging.Err(err))
}

func (m *Menu) message(ctx context.Context, msg *models.Message) {
	if msg.Chat.Type != models.ChatTypePrivate || msg.From == nil || msg.From.IsBot {
		return
	}
	v := &visit{userID: msg.From.ID, chatID: msg.Chat.ID, name: fullName(*msg.From)}
	if allowed, _ := m.sessions.allow(v.userID); !allowed {
		return
	}
	v.session = m.sessions.open(v.userID)
	defer v.close()
	in := v.input
	v.input = input{}

	switch {
	case isStart(msg.Text):
		m.opts.Operator.Reset(v.userID)
		m.hideKeyboard(ctx, v)
		s, err := m.startCommand(ctx, v, msg.Text)
		m.finish(ctx, v, s, err)
	case msg.ChatShared != nil:
		s, err := m.channelChosen(ctx, v, msg.ChatShared)
		m.finish(ctx, v, s, err)
	case msg.Text == buttonCancel:
		v.keyboard = true // it may be left from before a restart
		m.hideKeyboard(ctx, v)
		m.finish(ctx, v, m.start(ctx, v), nil)
	case in.kind != inputNone:
		s, err := m.userInput(ctx, v, in, msg)
		m.finish(ctx, v, s, err)
	default:
		if msg.Text != "" && m.opts.Operator.IsOperator(v.userID) {
			handled, err := m.opts.Operator.Text(ctx, domain.Press{UserID: v.userID, ChatID: v.chatID}, msg.Text)
			if err != nil {
				m.log.WarnContext(ctx, "operator action failed", logging.Event("operator_failed"), logging.Err(err))
			}
			if handled {
				return
			}
		}
		m.finish(ctx, v, m.start(ctx, v), nil)
	}
}

// startCommand handles /start with an optional invite code.
func (m *Menu) startCommand(ctx context.Context, v *visit, text string) (screen, error) {
	if err := m.opts.Members.SaveUser(ctx, v.userID, v.name); err != nil {
		return screen{}, err
	}
	code, ok := parseInvite(text)
	if !ok {
		return m.start(ctx, v), nil
	}
	id, err := m.opts.Members.AcceptInvite(ctx, domain.HashCode(code), v.userID)
	switch {
	case err == nil:
		v.profileID = id
		v.note = textInviteAccepted
		m.log.InfoContext(ctx, "administrator added", logging.Event("admin_added"), logging.Profile(id))
	case errors.Is(err, domain.ErrAlreadyMember):
		v.profileID = id
		v.note = textInviteMember
	case errors.Is(err, domain.ErrExpired):
		v.note = textInviteExpired
	case errors.Is(err, domain.ErrNotFound):
		v.note = textInviteUnknown
	default:
		return screen{}, err
	}
	return m.start(ctx, v), nil
}

// start returns the first screen: the last used profile, the only one or a list.
func (m *Menu) start(ctx context.Context, v *visit) screen {
	list, err := m.opts.Profiles.UserProfiles(ctx, v.userID)
	if err != nil {
		m.log.ErrorContext(ctx, "profiles are unavailable", logging.Event("menu_failed"), logging.Err(err))
		return screen{html: textFailed, kb: domain.Keyboard{{{Text: "🔄 Повторить", Data: "list"}}}}
	}
	for _, p := range list {
		if p.Profile.ID == v.profileID || len(list) == 1 {
			v.profileID = p.Profile.ID
			s, err := m.entry(ctx, v, target{p: p.Profile, role: p.Role})
			if err != nil {
				m.log.ErrorContext(ctx, "profile is unavailable", logging.Event("menu_failed"), logging.Err(err))
				break
			}
			return s
		}
	}
	return m.listScreen(v, list)
}

// hideKeyboard removes the reply keyboard of the channel choice.
func (m *Menu) hideKeyboard(ctx context.Context, v *visit) {
	if !v.keyboard {
		return
	}
	v.keyboard = false
	id, err := m.opts.Messenger.HideKeyboard(ctx, v.chatID, textKeyboardHidden)
	if err != nil {
		m.sendFailed(ctx, v.userID, err)
		return
	}
	_ = m.opts.Messenger.Delete(ctx, v.chatID, id)
	if v.requestID != 0 {
		_ = m.opts.Messenger.Delete(ctx, v.chatID, v.requestID)
		v.requestID = 0
	}
}

func fullName(u models.User) string {
	name := strings.Join(strings.Fields(u.FirstName+" "+u.LastName), " ")
	if name == "" {
		name = "Без имени"
	}
	return truncate(name, maxNameLen)
}

func truncate(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-1]) + "…"
}
