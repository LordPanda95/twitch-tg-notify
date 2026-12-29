package menu

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	invitePrefix = "i_"
	maxURLLen    = 2048
)

var (
	dataPattern   = regexp.MustCompile(`^([a-z]{1,10})(?::(\d{1,18}))?(?::(\d{1,18}))?$`)
	invitePattern = regexp.MustCompile(`^i_[A-Za-z0-9_-]{43}$`)
	hostPattern   = regexp.MustCompile(`^[\p{L}\p{N}]([\p{L}\p{N}.-]*[\p{L}\p{N}])?$`)
)

// command is parsed callback data. It is untrusted: it only names an action,
// rights are checked separately.
type command struct {
	action string
	// profileID is zero for actions without a profile.
	profileID int64
	arg       int64
}

func parseData(data string) (command, bool) {
	match := dataPattern.FindStringSubmatch(data)
	if match == nil {
		return command{}, false
	}
	// At most 18 digits always fit, an absent group gives zero.
	id, _ := strconv.ParseInt(match[2], 10, 64)
	arg, _ := strconv.ParseInt(match[3], 10, 64)
	return command{action: match[1], profileID: id, arg: arg}, true
}

func data(action string, args ...int64) string {
	for _, a := range args {
		action += ":" + strconv.FormatInt(a, 10)
	}
	return action
}

func isStart(text string) bool {
	return text == "/start" || strings.HasPrefix(text, "/start ")
}

// parseInvite returns the code of an invite from "/start i_<code>".
func parseInvite(text string) (string, bool) {
	arg := strings.TrimSpace(strings.TrimPrefix(text, "/start"))
	if !invitePattern.MatchString(arg) {
		return "", false
	}
	return arg[len(invitePrefix):], true
}

// validDonateURL checks a link before it is shown to viewers (9.6).
func validDonateURL(s string) bool {
	if len(s) > maxURLLen || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f || r == '\\' }) {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" {
		return false
	}
	host := u.Hostname()
	return hostPattern.MatchString(host) && strings.Contains(host, ".") && !strings.Contains(host, "..")
}
