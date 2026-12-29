// Package domain holds the types and interfaces shared by the components.
// Components depend on this package and never on each other.
package domain

import "time"

// SetupStep is a step of the connection wizard.
type SetupStep string

// Wizard steps in order.
const (
	StepTwitch   SetupStep = "twitch"
	StepChannel  SetupStep = "channel"
	StepDonation SetupStep = "donation"
	StepPreview  SetupStep = "preview"
	StepEnable   SetupStep = "enable"
	StepDone     SetupStep = "done"
)

// DefaultPostTemplate is used until the streamer sets their own text.
const DefaultPostTemplate = "🔴 Стрим начался!\n{stream}\n🎮 {game}"

// Profile is the configuration of one streamer. Empty strings and zero IDs mean "not set".
type Profile struct {
	ID                   int64
	SetupStep            SetupStep
	Enabled              bool
	Blocked              bool
	TwitchUserID         string
	TwitchLogin          string
	TelegramChannelID    int64
	TelegramChannelTitle string
	ChannelOK            bool
	DonateURL            string
	DonateURLManual      bool
	GoalEnabled          bool
	PostTemplate         string
	CustomImageFileID    string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// Configured reports whether the profile can be enabled (FR-8).
func (p Profile) Configured() bool { return p.TwitchUserID != "" && p.TelegramChannelID != 0 }

// Tracked reports whether the stream of the profile must be watched.
func (p Profile) Tracked() bool { return p.Enabled && !p.Blocked && p.Configured() }

// Role is a user's role in a profile.
type Role string

// Roles.
const (
	RoleOwner Role = "owner"
	RoleAdmin Role = "admin"
)

// User is a Telegram user known to the bot.
type User struct {
	TelegramID int64
	Name       string
	Reachable  bool
}

// Member is a user with a role in a profile.
type Member struct {
	User
	Role    Role
	AddedAt time.Time
}

// ProfileRole is a profile together with the role of the user who asked for it.
type ProfileRole struct {
	Profile Profile
	Role    Role
}

// ProfileLimits restricts profile creation.
type ProfileLimits struct {
	Total   int
	PerUser int
}

// DonattyStatus is the state of a Donatty connection.
type DonattyStatus string

// Donatty connection states.
const (
	DonattyActive            DonattyStatus = "active"
	DonattyRefreshing        DonattyStatus = "refreshing"
	DonattyReconnectRequired DonattyStatus = "reconnect_required"
)

// DonattyTokens is a decrypted token pair. Never log it.
type DonattyTokens struct {
	Access          string
	Refresh         string
	AccessExpiresAt time.Time
	RefreshedAt     time.Time
}

// DonattyAccount describes a connected Donatty account.
type DonattyAccount struct {
	StreamerID    string
	DisplayName   string
	DonatePageURL string
}

// DonattyConnection is a stored Donatty connection.
type DonattyConnection struct {
	ProfileID int64
	Account   DonattyAccount
	Tokens    DonattyTokens
	Status    DonattyStatus
}

// Provider is a service a streamer signs in to.
type Provider string

// Login providers.
const (
	ProviderTwitch  Provider = "twitch"
	ProviderDonatty Provider = "donatty"
)

// Login is a pending sign-in. Codes and cookies are stored only as hashes.
type Login struct {
	Provider   Provider
	ProfileID  int64
	TelegramID int64
	// CodeVerifier is the PKCE secret, set only for Donatty after Continue.
	CodeVerifier string
	ExpiresAt    time.Time
}

// LoginStart is saved when the streamer presses Continue.
type LoginStart struct {
	StateHash    string
	BrowserHash  string
	CodeVerifier string
}

// LoginFailure is a reason shown to the owner after an unsuccessful sign-in.
type LoginFailure string

// Login failure reasons.
const (
	LoginDenied LoginFailure = "denied"
	LoginLimit  LoginFailure = "limit"
	// LoginAccountUsed means the Donatty account works in another profile.
	LoginAccountUsed LoginFailure = "account_used"
	LoginUnavailable LoginFailure = "unavailable"
	LoginInvalid     LoginFailure = "invalid"
)

// TwitchUser is a Twitch account.
type TwitchUser struct {
	ID    string
	Login string
}

// Stream is a live stream reported by Twitch.
type Stream struct {
	ID           string
	UserID       string
	UserLogin    string
	UserName     string
	Title        string
	Game         string
	ThumbnailURL string
	StartedAt    time.Time
}

// Goal is an active donation goal. Amounts are decimal strings and must not be
// converted to floating point.
type Goal struct {
	Raised         string
	RaisedCurrency string
	Target         string
	TargetCurrency string
}

// StreamState is everything the bot remembers about the current stream of a profile.
type StreamState struct {
	ProfileID        int64
	IsLive           bool
	StreamID         string
	Title            string
	Game             string
	StartedAt        time.Time
	GoalText         string
	GoalFailures     int
	ImageHash        string
	PostChannelID    int64
	PostMessageID    int64
	SendStartedAt    time.Time
	SendAttempts     int
	PostRemoved      bool
	RemovePending    bool
	OfflineCount     int
	LastPostUpdateAt time.Time
}

// HasPost reports whether a published post is known.
func (s StreamState) HasPost() bool { return s.PostMessageID != 0 }

// PostRef points to a published post.
type PostRef struct {
	ChannelID int64
	MessageID int64
}

// ProfileStatus combines a profile with its stream state.
type ProfileStatus struct {
	Profile Profile
	State   StreamState
}

// ProfileFilter selects profiles in the operator panel.
type ProfileFilter string

// Operator panel filters.
const (
	FilterAll     ProfileFilter = "all"
	FilterLive    ProfileFilter = "live"
	FilterErrors  ProfileFilter = "errors"
	FilterBlocked ProfileFilter = "blocked"
)

// ProfileQuery is an operator panel search.
type ProfileQuery struct {
	Filter ProfileFilter
	// Search is a part of a Twitch login, untrusted input.
	Search      string
	ErrorsSince time.Time
	Limit       int
	Offset      int
}

// Stats is shown on the operator panel.
type Stats struct {
	Profiles         int
	Enabled          int
	Blocked          int
	Live             int
	DonattyConnected int
	Errors           int
}

// ProfileError is an error shown in the operator panel.
type ProfileError struct {
	ID        int64
	ProfileID int64
	Event     string
	CreatedAt time.Time
}

// OperatorAction is a journal record. ProfileID is zero for global actions.
type OperatorAction struct {
	Action    string
	ProfileID int64
	Details   string
	CreatedAt time.Time
}

// Keys of the app_state table.
const (
	StateRegistrationClosed  = "registration_closed"
	StateNotifyNewProfileOff = "notify_new_profile_off"
	StateLastBackupAt        = "last_backup_at"
)

// Service is an external service whose availability is monitored.
type Service string

// Monitored services.
const (
	ServiceTwitch   Service = "twitch"
	ServiceTelegram Service = "telegram"
	ServiceDonatty  Service = "donatty"
)

// Notice is a message to the people who manage a profile.
type Notice string

// Notices. The menu component owns the texts and buttons.
const (
	// NoticeDonattyLost asks the owner to reconnect Donatty (FR-21).
	NoticeDonattyLost Notice = "donatty_lost"
	// NoticePossibleDuplicate asks the owner to check the channel (FR-46).
	NoticePossibleDuplicate Notice = "possible_duplicate"
	// NoticePublishStopped offers to publish once more (FR-30).
	NoticePublishStopped Notice = "publish_stopped"
	// NoticeOutcomeUnknown says a post may have been left in the channel (FR-44).
	NoticeOutcomeUnknown Notice = "outcome_unknown"
	// NoticeRightsLost goes to the owner and all administrators (FR-43).
	NoticeRightsLost Notice = "rights_lost"
	// NoticeRightsRestored goes to the owner and all administrators.
	NoticeRightsRestored Notice = "rights_restored"
	// NoticeDraftExpiring warns the owner and administrators about deletion (FR-5).
	NoticeDraftExpiring Notice = "draft_expiring"
	// NoticeBlocked and NoticeUnblocked go to the owner (FR-48).
	NoticeBlocked   Notice = "blocked"
	NoticeUnblocked Notice = "unblocked"
)
