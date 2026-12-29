package domain

import "context"

// StreamSource returns live streams.
type StreamSource interface {
	// Streams returns live streams keyed by Twitch user ID. Channels without a
	// stream are absent. On any error the result must be ignored as a whole.
	Streams(ctx context.Context, userIDs []string) (map[string]Stream, error)
	// Preview downloads a stream screenshot. It returns ErrPreviewNotReady if
	// Twitch has not made one yet.
	Preview(ctx context.Context, thumbnailURL string) ([]byte, error)
}

// TwitchAuth signs streamers in with Twitch.
type TwitchAuth interface {
	AuthorizeURL(state string) string
	// Identify exchanges a code, reads the account and revokes the token.
	Identify(ctx context.Context, code string) (TwitchUser, error)
}

// DonattyAuth manages Donatty connections.
type DonattyAuth interface {
	// Enabled reports whether the operator configured a Donatty application.
	Enabled() bool
	// AuthorizeURL takes the PKCE verifier and sends only its challenge.
	AuthorizeURL(state, codeVerifier string) string
	// Connect exchanges a code and stores the connection. It returns
	// ErrDonattyLimit if no more streamers can be connected and
	// ErrDonattyAccountUsed if the account works in another profile.
	Connect(ctx context.Context, profileID int64, code, codeVerifier string) (DonattyAccount, error)
	// Disconnect revokes access and deletes the connection. The connection is
	// deleted even if the revocation failed, the error is returned then.
	Disconnect(ctx context.Context, profileID int64) error
}

// GoalSource returns donation goals.
type GoalSource interface {
	// ActiveGoal returns the newest active goal. Errors: ErrNoGoal, ErrNotFound
	// (not connected), ErrReconnectRequired, ErrTemporary.
	ActiveGoal(ctx context.Context, profileID int64) (Goal, error)
}

// LoginEvents receives results of sign-ins from the web pages.
type LoginEvents interface {
	// TwitchConnected binds the channel to the profile and tells the owner.
	TwitchConnected(ctx context.Context, login Login, user TwitchUser) error
	// DonattyConnected fills in the donate link and tells the owner.
	DonattyConnected(ctx context.Context, login Login, account DonattyAccount) error
	LoginFailed(ctx context.Context, login Login, reason LoginFailure)
}

// ProfileNotifier writes to the people who manage a profile.
type ProfileNotifier interface {
	// Notify returns an error if nobody got the message and it may be repeated.
	// People who blocked the bot are not an error.
	Notify(ctx context.Context, profileID int64, notice Notice) error
}

// PostController is how the menu and the operator panel affect posts. Every
// method takes the profile lock, so it never races with the monitor.
type PostController interface {
	// Refresh applies the current settings to the published post. It does
	// nothing if there is no post.
	Refresh(ctx context.Context, profileID int64) error
	// Change runs mutate under the profile lock, takes down the current post and
	// forgets the stream. The new settings are kept even if the post could not
	// be removed: the removal is retried later and the error is returned.
	// Use it to disable, block, and switch Twitch or Telegram channels.
	Change(ctx context.Context, profileID int64, mutate func(context.Context) error) error
	// TakeDown removes the post and does not publish it again during this stream.
	TakeDown(ctx context.Context, profileID int64) error
	// PublishAgain allows one more attempt after NoticePublishStopped.
	PublishAgain(ctx context.Context, profileID int64) error
	// ChannelRightsChanged handles a change of the bot's rights in a channel.
	ChannelRightsChanged(ctx context.Context, channelID int64, ok bool) error
	// Delete takes down the post and runs erase under the profile lock. The
	// profile is erased even if the post could not be removed: postRemoved is false then.
	Delete(ctx context.Context, profileID int64, erase func(context.Context) error) (postRemoved bool, err error)
}

// HealthReporter collects results of requests to external services.
type HealthReporter interface {
	// Report records a success (nil) or an availability failure of a service.
	Report(service Service, err error)
}

// Press is a button press or a text in a private chat. All fields except
// UserID and ChatID, which come from Telegram, are untrusted.
type Press struct {
	UserID int64
	ChatID int64
	// MessageID is the menu message, zero if a new one must be sent.
	MessageID  int64
	CallbackID string
	Data       string
}

// OperatorPrefix starts the callback data of the operator panel.
const OperatorPrefix = "o:"

// OperatorPanel is the operator's part of the menu. It checks the user itself.
type OperatorPanel interface {
	// IsOperator reports whether the panel exists for the user (3.10).
	IsOperator(userID int64) bool
	// Press handles callback data that starts with OperatorPrefix.
	Press(ctx context.Context, press Press) error
	// Text returns false if the panel is not waiting for a text.
	Text(ctx context.Context, press Press, text string) (handled bool, err error)
	// Reset cancels an unfinished input.
	Reset(userID int64)
}

// NewProfileListener is told about registrations.
type NewProfileListener interface {
	ProfileCreated(ctx context.Context, profileID int64)
}
