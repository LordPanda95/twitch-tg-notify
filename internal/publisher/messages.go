package publisher

import (
	"context"
	"errors"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

// send performs a call that creates a message and returns the message ID.
func (c *Client) send(ctx context.Context, method string, chatID int64, timeout time.Duration, do func(context.Context) (*models.Message, error)) (int64, error) {
	var id int64
	err := c.call(ctx, request{method: method, chatID: chatID, timeout: timeout, once: true, do: func(ctx context.Context) error {
		msg, err := do(ctx)
		if err == nil {
			id = int64(msg.ID)
		}
		return err
	}})
	if err == nil && id == 0 {
		// Accepted, but the message cannot be managed.
		return 0, methodError(method, domain.ErrOutcomeUnknown)
	}
	return id, err
}

func (c *Client) sendText(ctx context.Context, chatID int64, html string, markup models.ReplyMarkup) (int64, error) {
	return c.send(ctx, "sendMessage", chatID, requestTimeout, func(ctx context.Context) (*models.Message, error) {
		return c.bot.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:             chatID,
			Text:               html,
			ParseMode:          models.ParseModeHTML,
			LinkPreviewOptions: noPreview(),
			ReplyMarkup:        markup,
		})
	})
}

// Send sends a message. It returns domain.ErrOutcomeUnknown if the request was
// sent but not confirmed.
func (c *Client) Send(ctx context.Context, chatID int64, msg domain.Message) (int64, error) {
	var markup models.ReplyMarkup
	if len(msg.Keyboard) > 0 {
		markup = inlineKeyboard(msg.Keyboard)
	}
	return c.sendText(ctx, chatID, msg.HTML, markup)
}

// Edit replaces the text and the buttons of a message.
func (c *Client) Edit(ctx context.Context, chatID, messageID int64, msg domain.Message) error {
	return c.call(ctx, request{method: "editMessageText", chatID: chatID, timeout: requestTimeout, do: func(ctx context.Context) error {
		_, err := c.bot.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:             chatID,
			MessageID:          int(messageID),
			Text:               msg.HTML,
			ParseMode:          models.ParseModeHTML,
			LinkPreviewOptions: noPreview(),
			ReplyMarkup:        inlineKeyboard(msg.Keyboard),
		})
		return err
	}})
}

// Delete deletes a message.
func (c *Client) Delete(ctx context.Context, chatID, messageID int64) error {
	return c.call(ctx, request{method: "deleteMessage", chatID: chatID, timeout: requestTimeout, deletes: true, do: func(ctx context.Context) error {
		_, err := c.bot.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: chatID, MessageID: int(messageID)})
		return err
	}})
}

// AnswerCallback answers a button press. A press that is too old gives domain.ErrRejected.
func (c *Client) AnswerCallback(ctx context.Context, callbackID, text string, alert bool) error {
	return c.call(ctx, request{method: "answerCallbackQuery", timeout: requestTimeout, do: func(ctx context.Context) error {
		_, err := c.bot.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: callbackID, Text: text, ShowAlert: alert})
		return err
	}})
}

// RequestChannel shows a button that opens the list of channels where the user
// has the rights the bot needs. The Bot API requires the user's rights to include
// the bot's. Telegram adds the bot to the chosen channel itself, so channels
// without the bot are listed too.
func (c *Client) RequestChannel(ctx context.Context, chatID int64, req domain.ChannelRequest) (int64, error) {
	rights := &models.ChatAdministratorRights{CanPostMessages: true, CanEditMessages: true, CanDeleteMessages: true}
	return c.sendText(ctx, chatID, req.Text, &models.ReplyKeyboardMarkup{
		Keyboard: [][]models.KeyboardButton{
			{{Text: req.ButtonText, RequestChat: &models.KeyboardButtonRequestChat{
				RequestID:               req.RequestID,
				ChatIsChannel:           true,
				UserAdministratorRights: rights,
				BotAdministratorRights:  rights,
				RequestTitle:            true,
			}}},
			{{Text: req.CancelText}},
		},
		ResizeKeyboard:  true,
		OneTimeKeyboard: true,
	})
}

// HideKeyboard sends a message that removes the reply keyboard.
func (c *Client) HideKeyboard(ctx context.Context, chatID int64, html string) (int64, error) {
	return c.sendText(ctx, chatID, html, &models.ReplyKeyboardRemove{RemoveKeyboard: true})
}

// Member returns the rights of a user, the zero value if they are not in the chat.
func (c *Client) Member(ctx context.Context, chatID, userID int64) (domain.ChatMember, error) {
	member, err := c.member(ctx, chatID, userID)
	if errors.Is(err, errAbsent) {
		return domain.ChatMember{}, nil
	}
	return member, err
}

// BotMember returns the bot's rights, domain.ErrNoRights if it is not in the chat.
func (c *Client) BotMember(ctx context.Context, chatID int64) (domain.ChatMember, error) {
	me, err := c.identity(ctx)
	if err != nil {
		return domain.ChatMember{}, err
	}
	member, err := c.member(ctx, chatID, me.id)
	if errors.Is(err, errAbsent) {
		return domain.ChatMember{}, methodError(methodMember, domain.ErrNoRights)
	}
	return member, err
}

// member returns errAbsent if the user is not in the chat.
func (c *Client) member(ctx context.Context, chatID, userID int64) (domain.ChatMember, error) {
	var member *models.ChatMember
	err := c.call(ctx, request{method: methodMember, chatID: chatID, timeout: requestTimeout, do: func(ctx context.Context) error {
		var err error
		member, err = c.bot.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: chatID, UserID: userID})
		return err
	}})
	if err != nil {
		return domain.ChatMember{}, err
	}
	switch {
	case member == nil, member.Type == models.ChatMemberTypeLeft, member.Type == models.ChatMemberTypeBanned:
		return domain.ChatMember{}, errAbsent
	case member.Owner != nil:
		return domain.ChatMember{Admin: true, CanPost: true, CanEdit: true, CanDelete: true}, nil
	case member.Administrator != nil:
		a := member.Administrator
		return domain.ChatMember{Admin: true, CanPost: a.CanPostMessages, CanEdit: a.CanEditMessages, CanDelete: a.CanDeleteMessages}, nil
	}
	return domain.ChatMember{}, nil
}

// BotUsername returns the bot's username without @.
func (c *Client) BotUsername(ctx context.Context) (string, error) {
	me, err := c.identity(ctx)
	return me.username, err
}

// identity asks Telegram once and remembers the answer.
func (c *Client) identity(ctx context.Context) (identity, error) {
	c.meMu.Lock()
	me := c.me
	c.meMu.Unlock()
	if me.id != 0 {
		return me, nil
	}
	err := c.call(ctx, request{method: "getMe", timeout: requestTimeout, do: func(ctx context.Context) error {
		user, err := c.bot.GetMe(ctx)
		if err == nil {
			me = identity{id: user.ID, username: user.Username}
		}
		return err
	}})
	if err != nil {
		return identity{}, err
	}
	c.meMu.Lock()
	c.me = me
	c.meMu.Unlock()
	return me, nil
}

func noPreview() *models.LinkPreviewOptions {
	return &models.LinkPreviewOptions{IsDisabled: bot.True()}
}
