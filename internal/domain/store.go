package domain

import (
	"context"
	"time"
)

// Methods that take a profileID touch only that profile. A missing row is
// reported as ErrNotFound.

// ProfileStore stores profile settings.
type ProfileStore interface {
	// CreateProfile checks the limits and the registration switch in one transaction.
	CreateProfile(ctx context.Context, ownerID int64, limits ProfileLimits) (Profile, error)
	Profile(ctx context.Context, profileID int64) (Profile, error)
	UserProfiles(ctx context.Context, telegramID int64) ([]ProfileRole, error)
	DeleteProfile(ctx context.Context, profileID int64) error

	SetSetupStep(ctx context.Context, profileID int64, step SetupStep) error
	SetEnabled(ctx context.Context, profileID int64, enabled bool) error
	SetBlocked(ctx context.Context, profileID int64, blocked bool) error
	SetTwitch(ctx context.Context, profileID int64, user TwitchUser) error
	// SetTelegramChannel also marks the channel as accessible.
	SetTelegramChannel(ctx context.Context, profileID, channelID int64, title string) error
	// SetChannelOK reports whether the value changed.
	SetChannelOK(ctx context.Context, profileID int64, ok bool) (changed bool, err error)
	// SetDonateURL clears the link if url is empty.
	SetDonateURL(ctx context.Context, profileID int64, url string, manual bool) error
	SetGoalEnabled(ctx context.Context, profileID int64, enabled bool) error
	SetPostTemplate(ctx context.Context, profileID int64, template string) error
	SetCustomImage(ctx context.Context, profileID int64, fileID string) error

	// DraftsToWarn returns profiles without Twitch untouched since the given
	// time whose members were not warned yet.
	DraftsToWarn(ctx context.Context, untouchedSince time.Time) ([]int64, error)
	MarkDraftWarned(ctx context.Context, profileID int64) error
	// DeleteExpiredDraft deletes a draft only if it is still untouched since the
	// given time and was warned about no later than warnedBefore.
	DeleteExpiredDraft(ctx context.Context, profileID int64, untouchedSince, warnedBefore time.Time) (bool, error)
	ExpiredDrafts(ctx context.Context, untouchedSince, warnedBefore time.Time) ([]int64, error)
}

// MemberStore stores users, roles and invites.
type MemberStore interface {
	// SaveUser creates or renames a user and marks them as reachable.
	SaveUser(ctx context.Context, telegramID int64, name string) error
	User(ctx context.Context, telegramID int64) (User, error)
	SetReachable(ctx context.Context, telegramID int64, reachable bool) error
	// Role returns ErrNotFound if the user has no role in the profile.
	Role(ctx context.Context, profileID, telegramID int64) (Role, error)
	Members(ctx context.Context, profileID int64) ([]Member, error)
	// RemoveAdmin never removes the owner.
	RemoveAdmin(ctx context.Context, profileID, telegramID int64) error
	// TransferOwnership swaps the roles of the owner and an administrator and
	// cancels pending invites and sign-ins.
	TransferOwnership(ctx context.Context, profileID, fromID, toID int64, maxPerUser int) error
	CreateInvite(ctx context.Context, profileID int64, codeHash string, expiresAt time.Time) error
	// AcceptInvite uses up the invite. Errors: ErrNotFound, ErrExpired,
	// ErrAlreadyMember (the invite stays valid then).
	AcceptInvite(ctx context.Context, codeHash string, telegramID int64) (profileID int64, err error)
	// ReachableOwners returns distinct owners who can be written to.
	ReachableOwners(ctx context.Context) ([]int64, error)
}

// LoginStore stores pending sign-ins.
type LoginStore interface {
	CreateLogin(ctx context.Context, linkHash string, login Login) error
	// LoginByLink does not change the sign-in. Errors: ErrNotFound, ErrExpired.
	LoginByLink(ctx context.Context, linkHash string) (Login, error)
	// StartLogin saves the state for a link. Repeated calls replace the state.
	StartLogin(ctx context.Context, linkHash string, start LoginStart) (Login, error)
	// FinishLogin deletes the sign-in with this state and returns it. With
	// ErrExpired and ErrBrowserMismatch the sign-in is deleted and returned too.
	FinishLogin(ctx context.Context, stateHash, browserHash string) (Login, error)
	DeleteExpiredLogins(ctx context.Context) error
}

// DonattyStore stores Donatty connections, tokens are encrypted at rest.
type DonattyStore interface {
	DonattyConnection(ctx context.Context, profileID int64) (DonattyConnection, error)
	// DonattySlotFree reports whether the profile may be connected. A zero
	// limit means no limit.
	DonattySlotFree(ctx context.Context, profileID int64, limit int) (bool, error)
	// SaveDonattyConnection creates or replaces a connection and drops a lost
	// connection of the same account in another profile. ErrDonattyAccountUsed is
	// checked first, so ErrDonattyLimit means the account is not used elsewhere.
	SaveDonattyConnection(ctx context.Context, conn DonattyConnection, limit int) error
	DeleteDonattyConnection(ctx context.Context, profileID int64) error
	// BeginDonattyRefresh atomically moves active to refreshing. Errors:
	// ErrRefreshInProgress, ErrReconnectRequired.
	BeginDonattyRefresh(ctx context.Context, profileID int64) (DonattyConnection, error)
	// CompleteDonattyRefresh saves the new pair and returns to active.
	CompleteDonattyRefresh(ctx context.Context, profileID int64, tokens DonattyTokens) error
	// CancelDonattyRefresh returns to active when the token was certainly not used.
	CancelDonattyRefresh(ctx context.Context, profileID int64) error
	// RequireDonattyReconnect reports whether the status changed.
	RequireDonattyReconnect(ctx context.Context, profileID int64) (changed bool, err error)
	// UnreportedDonattyLosses returns profiles whose owners do not know yet that
	// access was lost.
	UnreportedDonattyLosses(ctx context.Context) ([]int64, error)
	MarkDonattyLossReported(ctx context.Context, profileID int64) error
	// InterruptedDonattyRefreshes returns profiles left in refreshing by a crash.
	InterruptedDonattyRefreshes(ctx context.Context) ([]int64, error)
	// StaleDonattyConnections returns active connections refreshed before the given time.
	StaleDonattyConnections(ctx context.Context, refreshedBefore time.Time) ([]int64, error)
	CountDonattyConnections(ctx context.Context) (int, error)
}

// StreamStore stores the state of streams and posts.
type StreamStore interface {
	// StreamState returns the zero state if nothing is known yet.
	StreamState(ctx context.Context, profileID int64) (StreamState, error)
	SaveStreamState(ctx context.Context, state StreamState) error
	// WatchedProfiles returns tracked profiles and all profiles that still have
	// a post or an unknown send outcome.
	WatchedProfiles(ctx context.Context) ([]ProfileStatus, error)
	// UpdateTwitchLogin follows a rename without counting as a settings change.
	UpdateTwitchLogin(ctx context.Context, profileID int64, login string) error
	ProfilesByChannel(ctx context.Context, channelID int64) ([]int64, error)
}

// ErrorRecorder saves errors for the operator panel.
type ErrorRecorder interface {
	RecordProfileError(ctx context.Context, profileID int64, event string) error
}

// OperatorStore serves the operator panel. It is the only store that lists
// profiles of different owners.
type OperatorStore interface {
	ErrorRecorder
	Stats(ctx context.Context, errorsSince time.Time) (Stats, error)
	FindProfiles(ctx context.Context, query ProfileQuery) (page []ProfileStatus, total int, err error)
	LastProfileError(ctx context.Context, profileID int64) (ProfileError, error)
	RecentErrors(ctx context.Context, since time.Time, limit int) ([]ProfileError, error)
	DeleteOldErrors(ctx context.Context, before time.Time) error
	LogOperatorAction(ctx context.Context, action OperatorAction) error
	// AppState returns an empty string for an unknown key.
	AppState(ctx context.Context, key string) (string, error)
	SetAppState(ctx context.Context, key, value string) error
}

// Backuper makes database copies.
type Backuper interface {
	Backup(ctx context.Context) error
}
