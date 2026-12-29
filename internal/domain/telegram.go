package domain

import "context"

// Button is an inline button. Exactly one of Data and URL is set.
type Button struct {
	Text string
	Data string
	URL  string
}

// Keyboard is a list of button rows.
type Keyboard [][]Button

// Message is an HTML message with optional inline buttons.
type Message struct {
	HTML     string
	Keyboard Keyboard
}

// ChannelRequest asks the user to choose a channel with a system button.
type ChannelRequest struct {
	Text       string
	ButtonText string
	CancelText string
	RequestID  int32
}

// ChatMember describes the rights of a user or the bot in a chat.
type ChatMember struct {
	// Admin is true for the creator and administrators.
	Admin     bool
	CanPost   bool
	CanEdit   bool
	CanDelete bool
}

// CanPublish reports whether the bot has every right it needs in a channel.
func (m ChatMember) CanPublish() bool { return m.Admin && m.CanPost && m.CanEdit && m.CanDelete }

// Messenger talks to users. All methods go through the shared rate limiter and
// return errors that match the Telegram errors of this package.
type Messenger interface {
	Send(ctx context.Context, chatID int64, msg Message) (messageID int64, err error)
	// Edit treats "message is not modified" as success.
	Edit(ctx context.Context, chatID, messageID int64, msg Message) error
	Delete(ctx context.Context, chatID, messageID int64) error
	AnswerCallback(ctx context.Context, callbackID, text string, alert bool) error
	// RequestChannel shows a reply keyboard with a KeyboardButtonRequestChat.
	RequestChannel(ctx context.Context, chatID int64, req ChannelRequest) (messageID int64, err error)
	// HideKeyboard sends a message that removes the reply keyboard.
	HideKeyboard(ctx context.Context, chatID int64, html string) (messageID int64, err error)
	// Member returns the rights of a user in a chat, the zero value if they are not in it.
	Member(ctx context.Context, chatID, userID int64) (ChatMember, error)
	// BotMember returns the bot's own rights in a chat.
	BotMember(ctx context.Context, chatID int64) (ChatMember, error)
	// BotUsername returns the bot's username without @.
	BotUsername(ctx context.Context) (string, error)
}

// Image is the picture of a post. With both fields empty the built-in placeholder is used.
type Image struct {
	// FileID is a picture stored by Telegram.
	FileID string
	// JPEG is a downloaded stream preview.
	JPEG []byte
}

// PostData is the source of a post. All text comes from outside and is untrusted.
type PostData struct {
	Template string
	// ChannelLogin builds the Twitch link, ChannelName is shown to readers.
	ChannelLogin string
	ChannelName  string
	Title        string
	Game         string
	DonateURL    string
	// DonateText is the text of the donate button, for example a goal progress.
	// Empty means the default text.
	DonateText string
}

// Post is a rendered post.
type Post struct {
	CaptionHTML string
	Keyboard    Keyboard
}

// RemoveResult tells how a post was taken down.
type RemoveResult string

// Remove results.
const (
	PostDeleted RemoveResult = "deleted"
	// PostClosed means the post could not be deleted and was marked as finished (FR-41).
	PostClosed RemoveResult = "closed"
)

// Publisher manages posts in channels. It keeps no state between calls.
type Publisher interface {
	// ValidateTemplate returns a *TemplateError if the template cannot be used.
	ValidateTemplate(template string) error
	Render(data PostData) (Post, error)
	// Send publishes a post and never repeats a request that may have been delivered:
	// it returns ErrOutcomeUnknown instead (FR-46).
	Send(ctx context.Context, chatID int64, post Post, image Image) (PostRef, error)
	// EditMedia replaces the picture, the caption and the buttons in one request.
	EditMedia(ctx context.Context, ref PostRef, post Post, image Image) error
	// EditCaption replaces the caption and the buttons and keeps the picture.
	EditCaption(ctx context.Context, ref PostRef, post Post) error
	// Remove deletes the post or marks it as finished. It returns ErrPostNotFound
	// if the post is already gone.
	Remove(ctx context.Context, ref PostRef) (RemoveResult, error)
}
