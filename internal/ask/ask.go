// Package ask reads the ask fields of Ask 1.0 (spec/ask-1.0.md, section 5) and matches answers (section 10.1).
package ask

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The protocol's limits.
const (
	MinChoices     = 2
	MaxChoices     = 8
	MaxChoiceRunes = 32
	MaxReplyRunes  = 1000
	MaxWait        = 15 * time.Minute
	MaxExpiry      = 7 * 24 * time.Hour
	DefaultExpiry  = 24 * time.Hour
	MaxCallbackLen = 2000
	maxDuration    = 16

	MaxMessageRunes = 4096
	MaxTitleRunes   = 256
	MaxURLLen       = 2048
	MaxIdemKeyLen   = 128
	MaxBodyBytes    = 64 << 10
)

// FieldError is a sender's mistake in one field. Its text is the sentence the error response carries.
type FieldError struct {
	Field string
	Msg   string
}

func (e *FieldError) Error() string { return "The " + e.Field + " " + e.Msg + "." }

// Fields are an ask's parts as a sender wrote them: header values, form fields or JSON.
type Fields struct {
	Actions   string   // the Actions header or form field: choices separated by commas, semicolons or line breaks
	Choices   []string // JSON: the choices themselves
	Reply     string
	Default   string
	Wait      string
	Expires   string
	Sensitive string
	Callback  string
}

// Ask is what a sender asked, read.
type Ask struct {
	Choices   []string
	Reply     bool
	Default   string // empty for none
	Wait      time.Duration
	Expires   time.Duration
	Sensitive bool
	Callback  string
}

// Options change what Read allows.
type Options struct {
	// LocalCallbacks allows http callbacks and callbacks to addresses that are not public. For tests only: a
	// server that allows them does not conform (section 13.1).
	LocalCallbacks bool
}

// Read reads the ask fields. It returns nil, nil for a message that asks nothing.
func Read(f Fields, o Options) (*Ask, error) {
	choices := append([]string(nil), f.Choices...)
	choices = append(choices, splitChoices(f.Actions)...)
	reply, ok := YesNo(f.Reply)
	if !ok {
		return nil, &FieldError{"reply", "is yes or no"}
	}
	sensitive, ok := YesNo(f.Sensitive)
	if !ok {
		return nil, &FieldError{"sensitive", "is yes or no"}
	}
	nonEmpty := 0
	for _, c := range choices {
		if strings.TrimSpace(c) != "" {
			nonEmpty++
		}
	}
	if nonEmpty == 0 && !reply {
		// Section 5.7: these mean something only for an ask, so a sender learns at once that nothing was asked.
		for _, extra := range [...]struct{ name, v string }{{"default", f.Default}, {"wait", f.Wait},
			{"sensitive", f.Sensitive}, {"callback", f.Callback}} {
			if strings.TrimSpace(extra.v) != "" {
				return nil, &FieldError{extra.name, "needs choices (Actions) or a reply (Reply: yes)"}
			}
		}
		return nil, nil
	}
	a := &Ask{Reply: reply, Sensitive: sensitive, Choices: []string{}}
	seen := map[string]bool{}
	for _, c := range choices {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if !IsText(c) {
			return nil, &FieldError{"actions", "must be valid text"}
		}
		if utf8.RuneCountInString(c) > MaxChoiceRunes {
			return nil, &FieldError{"actions", fmt.Sprintf("are at most %d characters each", MaxChoiceRunes)}
		}
		k := strings.ToLower(c)
		if seen[k] {
			return nil, &FieldError{"actions", "must differ from each other"}
		}
		seen[k] = true
		a.Choices = append(a.Choices, c)
	}
	switch n := len(a.Choices); {
	case n > MaxChoices:
		return nil, &FieldError{"actions", fmt.Sprintf("are at most %d choices", MaxChoices)}
	case n > 0 && n < MinChoices:
		return nil, &FieldError{"actions", fmt.Sprintf("are at least %d choices", MinChoices)}
	}
	if d := strings.TrimSpace(f.Default); d != "" {
		ans, ok := a.matchChoice(d)
		if !ok {
			return nil, &FieldError{"default", "is one of the choices"}
		}
		a.Default = ans
	}
	var err error
	if a.Wait, err = readDuration("wait", f.Wait, MaxWait); err != nil {
		return nil, err
	}
	if a.Expires, err = readDuration("expires", f.Expires, MaxExpiry); err != nil {
		return nil, err
	}
	if a.Expires == 0 {
		a.Expires = DefaultExpiry
	}
	if a.Wait > a.Expires {
		a.Expires = a.Wait
	}
	if a.Callback, err = readCallback(f.Callback, o); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *Ask) matchChoice(answer string) (string, bool) {
	for _, c := range a.Choices {
		if strings.EqualFold(c, answer) {
			return c, true
		}
	}
	return "", false
}

// Match reads an answer (section 10.1): one of the choices whatever its case, recorded as the sender spelled it,
// or a written reply when the ask takes one.
func Match(choices []string, reply bool, answer string) (string, bool) {
	answer = strings.TrimSpace(answer)
	if answer == "" || !IsText(answer) {
		return "", false
	}
	a := Ask{Choices: choices}
	if c, ok := a.matchChoice(answer); ok {
		return c, true
	}
	if reply && utf8.RuneCountInString(answer) <= MaxReplyRunes {
		return answer, true
	}
	return "", false
}

// IsText says whether s is valid UTF-8 without NUL.
func IsText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

func splitChoices(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || r == '\n' })
}

// YesNo reads a yes/no word (section 5.6); ok is false for anything else.
func YesNo(v string) (yes, ok bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "no", "false", "off":
		return false, true
	case "1", "yes", "true", "on", "text":
		return true, true
	}
	return false, false
}

// ParseDuration reads a duration (section 5.5): bare seconds, or a number with s, m, h or d. Combined units
// (1h30m) and fractions are read too.
func ParseDuration(v string) (time.Duration, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || len(v) > maxDuration {
		return 0, false
	}
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second, n >= 0
	}
	if num, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(num)
		return time.Duration(n) * 24 * time.Hour, err == nil && n >= 0
	}
	d, err := time.ParseDuration(v)
	return d, err == nil && d >= 0
}

func readDuration(field, v string, limit time.Duration) (time.Duration, error) {
	if strings.TrimSpace(v) == "" {
		return 0, nil
	}
	d, ok := ParseDuration(v)
	if !ok {
		return 0, &FieldError{field, "is a duration such as 90s, 10m or 1h"}
	}
	if d > limit {
		lim := strconv.Itoa(int(limit/time.Minute)) + " minutes"
		if limit%(24*time.Hour) == 0 {
			lim = strconv.Itoa(int(limit/(24*time.Hour))) + " days"
		}
		return 0, &FieldError{field, "is at most " + lim}
	}
	return d.Truncate(time.Second), nil
}

// readCallback checks a callback address when the message is sent (section 13.1). Where the name resolves is
// checked again when the server connects.
func readCallback(v string, o Options) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	if len(v) > MaxCallbackLen {
		return "", &FieldError{"callback", fmt.Sprintf("is at most %d characters", MaxCallbackLen)}
	}
	bad := &FieldError{"callback", "is an https address, like https://example.com/answers"}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.Opaque != "" || strings.ContainsAny(v, " \t\r\n\"<>\\`{}|^") {
		return "", bad
	}
	if u.Scheme != "https" && !(o.LocalCallbacks && u.Scheme == "http") {
		return "", bad
	}
	if u.User != nil {
		return "", &FieldError{"callback", "has no username or password in it"}
	}
	if u.Fragment != "" || strings.Contains(v, "#") {
		return "", &FieldError{"callback", "has no #fragment"}
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !o.LocalCallbacks {
		if why := Reserved(ip); why != "" {
			return "", &FieldError{"callback", "is a public address, not a " + why + " one"}
		}
	}
	return u.String(), nil
}

var reservedPrefixes = []struct {
	p   netip.Prefix
	why string
}{
	{netip.MustParsePrefix("0.0.0.0/8"), "reserved"},
	{netip.MustParsePrefix("100.64.0.0/10"), "shared"},
	{netip.MustParsePrefix("192.0.0.0/24"), "reserved"},
	{netip.MustParsePrefix("192.0.2.0/24"), "documentation"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking"},
	{netip.MustParsePrefix("198.51.100.0/24"), "documentation"},
	{netip.MustParsePrefix("203.0.113.0/24"), "documentation"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved"},
	{netip.MustParsePrefix("64:ff9b:1::/48"), "translation"},
	{netip.MustParsePrefix("2001:db8::/32"), "documentation"},
	{netip.MustParsePrefix("2001::/23"), "reserved"},
}

// Reserved says why ip is not a public address, or "" when it is one.
func Reserved(ip net.IP) string {
	switch {
	case ip.IsLoopback():
		return "loopback"
	case ip.IsPrivate():
		return "private"
	case ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():
		return "link-local"
	case ip.IsUnspecified():
		return "unspecified"
	case ip.IsMulticast(), ip.IsInterfaceLocalMulticast():
		return "multicast"
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return "invalid"
	}
	addr = addr.Unmap()
	for _, r := range reservedPrefixes {
		if r.p.Contains(addr) {
			return r.why
		}
	}
	return ""
}
