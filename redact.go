package main

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

const masked = "[redacted]"

// A redactor hides credentials and contact details before logs reach an AI, an
// audit record or, when configured, storage. It works on patterns and cannot
// find everything; a secret in a form of its own needs a redact_patterns rule.
type redactor struct {
	rules []maskRule
	// Set for filters: what stands for a secret, and a code for a contact.
	mark    string
	contact func(string) string
}

func (r redactor) hidden() string { return cmp.Or(r.mark, masked) }

type maskRule struct {
	re *regexp.Regexp
	// needs lists what a text must hold one of, in lower case, for the pattern
	// to match. Looking for that first is much faster than the pattern.
	needs []string
	// digits is how many the shortest match has, for patterns of numbers.
	digits int
	// contact marks details of a person rather than a secret.
	contact bool
	// with may keep a match or part of it. It gets the match and its groups.
	with func(m []string) string
}

// Names of values that are secret, wherever they appear in a longer name.
const secretNames = `(?:access|api|private|secret|account|encryption|signing)[_-]?key|password|passwd|passphrase|passcode|pwd|[_-]pass|token|secret`

// What may follow such a name without changing what it holds.
const secretEnding = `s?(?:[_-]?(?:old|new|hash|value|current|previous|backup|confirm|confirmation|encrypted|[0-9]+))?`

// A name may stand in JSON inside a string, where its quotes are escaped.
const (
	separator = `\\*["']?\s*(?:=>|:=|[=:：])\s*`
	quoted    = `"(?:[^"\\\r\n]|\\.)*(?:"|$)|'(?:[^'\\\r\n]|\\.)*(?:'|$)|` +
		`\\"(?:\\\\\\"|\\\\|\\[^"\\]|[^"\\\r\n])*(?:\\"|$)|\\{2,}"[^"\r\n]*(?:"|$)`
	plain = `[^\s,}]+`
)

var defaultRules = []maskRule{
	{needs: []string{"private key"}, re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|$)`)},
	{needs: []string{"</"}, re: regexp.MustCompile(`(?i)(<[\w:.-]*(?:` + secretNames + `)` + secretEnding + `(?:\s[^<>]*)?>)[^<]+`), with: keepStart},
	// The user and password of a connection address. The host stays.
	{needs: []string{"://"}, re: regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://)[^\s/"'<>\\]+@`), with: func(m []string) string { return m[1] + masked + "@" }},
	{needs: []string{"@"}, re: regexp.MustCompile(`(?i)[^\s:/@"'=]+:[^\s"']+(@(?:tcp|unix)\()`), with: func(m []string) string { return masked + m[1] }},
	// The same where a preview ends before the host. A port is not a password.
	{needs: []string{"://"}, re: regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://)[^\s/"'<>\\@:\[]*:([^\s/"'<>\\@]*)$`), with: func(m []string) string {
		if port.MatchString(m[2]) {
			return m[0]
		}
		return m[1] + masked
	}},
	{needs: []string{"@"}, re: regexp.MustCompile(`(?i)[^\s:/@"'=]+:[^\s"'@]+(@(?:t|tc|tcp|u|un|uni|unix)?)$`), with: func(m []string) string { return masked + m[1] }},
	{needs: []string{"authorization"}, re: regexp.MustCompile(`(?i)(?:proxy-)?authorization` + separator + `\[?(?:` + quoted +
		`|(?:digest|aws4-hmac-sha256|oauth|signature|hawk)\s[^\r\n]*` +
		`|(?:basic|bearer|token|negotiate|ntlm|key|apikey|api-key|splunk|bot)\s+` + plain + `|` + plain + `)`)},
	{needs: []string{"cookie"}, re: regexp.MustCompile(`(?i)(?:set-)?cookies?` + separator + `\[?(?:` + quoted + `|` + cookiePair + `(?:;\s*` + cookiePair + `)*)`), with: keepCount},
	{needs: []string{"key", "pass", "pwd", "token", "secret"}, re: regexp.MustCompile(`(?i)(?:` + secretNames + `)` + secretEnding + separator + `(?:` + quoted + `|` + plain + `)`), with: keepCount},
	{needs: []string{"密码", "口令", "令牌", "密钥"}, re: regexp.MustCompile(`(?:密码|口令|令牌|密钥)` + separator + `(?:` + quoted + `|` + plain + `)`)},
	{contact: true, needs: []string{"phone", "mobile", "mail"}, re: regexp.MustCompile(`(?i)(?:\b|_)(?:phone(?:[_-]?number)?|mobile|e[_-]?mail)` + separator + `(?:` + quoted + `|` + plain + `)`)},
	{needs: []string{"--"}, re: regexp.MustCompile(`(?i)(--(?:[a-z0-9]+-)*(?:` + secretNames + `)\s+)(?:` + quoted + `|[^\s-]\S*)`), with: keepStart},
	{needs: []string{"sig"}, re: regexp.MustCompile(`(?i)([?&](?:x-amz-)?sig(?:nature)?=)[^&\s"'<>\\]+`), with: keepStart},
	{needs: []string{"bearer"}, re: regexp.MustCompile(`(?i)\bbearer\s+[^\s"'<>,]+`)},
	{needs: []string{"basic"}, re: regexp.MustCompile(`(?i)\bbasic\s+([a-z0-9+/]{4,}={0,2})`), with: func(m []string) string {
		// "basic" is also an ordinary word: the rest must decode to user:password.
		encoded := strings.TrimRight(m[1], "=")
		if len(encoded)%4 == 1 { // cut in a preview
			encoded = encoded[:len(encoded)-1]
		}
		if text, err := base64.RawStdEncoding.DecodeString(encoded); err != nil || !strings.Contains(string(text), ":") {
			return m[0]
		}
		return masked
	}},
	{needs: []string{"cairn_", "sk-"}, re: regexp.MustCompile(`(?i)\b(cairn_[wrbh]_|sk-)[a-z0-9_.-]{8,}`)},
	// Tokens that say what they are.
	{needs: []string{"eyj", "gh", "glpat-", "npm_", "hf_", "xox", "xapp-", "aiza", "ya29.", "akia", "asia", "k_live_", "k_test_", "whsec_", "sg."}, re: regexp.MustCompile(`\b(?:eyJ[\w-]{8,}\.[\w-]{8,}(?:\.[\w-]*)*` +
		`|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\w{20,}|glpat-[\w-]{16,}|npm_[A-Za-z0-9]{30,}|hf_[A-Za-z0-9]{30,}` +
		`|xox[a-z]-[\w-]{10,}|xapp-[\w-]{10,}|AIza[\w-]{30,}|ya29\.[\w-]{20,}|(?:AKIA|ASIA)[A-Z0-9]{16}` +
		`|(?:sk|rk)_(?:live|test)_\w{10,}|whsec_[\w+/=]{16,}|SG\.[\w-]{16,}\.[\w-]{16,})`)},
	{needs: []string{"hooks.slack.com"}, re: regexp.MustCompile(`(hooks\.slack\.com/)[^\s"'<>\\]+`), with: keepStart},
	{contact: true, needs: []string{"@"}, re: regexp.MustCompile(`(?i)\b[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}\b`)},
	{contact: true, digits: 11, re: regexp.MustCompile(`\b1[3-9]\d{9}\b`)},
	{contact: true, digits: 8, needs: []string{"+"}, re: regexp.MustCompile(`\+\d{1,3}[-. ]?(\d[-. ]?){7,13}\d\b`)},
	// Numbers of cards and Chinese identity cards carry a check digit, which
	// tells most of them from order numbers and other IDs.
	{contact: true, digits: 17, re: regexp.MustCompile(`\b[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]\b`), with: onlyIf(validIdentityNumber)},
	{contact: true, digits: 15, re: regexp.MustCompile(`\b(?:(?:4\d{3}|5[1-5]\d{2}|2[2-7]\d{2}|6\d{3})(?:[ -]?\d{4}){3}|62\d{15,17}|3[47]\d{2}[ -]?\d{6}[ -]?\d{5})\b`), with: onlyIf(validCardNumber)},
}

var port = regexp.MustCompile(`^\d{0,5}$`)

const cookiePair = `[^\s;"'=\\]*=?(?:"[^"]*"|[^\s;"'\\]*)`

func keepStart(m []string) string { return m[1] + masked }

func onlyIf(valid func(string) bool) func([]string) string {
	return func(m []string) string {
		if valid(m[0]) {
			return masked
		}
		return m[0]
	}
}

var assignment = regexp.MustCompile(`^(.*?)` + separator + `(.*)$`)

// keepCount leaves what only looks like a secret: see harmless.
func keepCount(m []string) string {
	if parts := assignment.FindStringSubmatch(m[0]); parts != nil && harmless(parts[1], strings.Trim(parts[2], `\"'`)) {
		return m[0]
	}
	return masked
}

var number = regexp.MustCompile(`^-?\d{1,12}(?:\.\d+)?[;)\]]*$`)

// harmless reports a count, as in max_tokens=4096, or the PWD of a process,
// which is its directory.
func harmless(name, value string) bool {
	name = strings.ToLower(name)
	if strings.HasSuffix(name, "s") && !strings.HasSuffix(name, "pass") {
		return number.MatchString(value)
	}
	return strings.HasSuffix(name, "pwd") && (strings.HasPrefix(value, "/") || len(value) > 2 && value[1] == ':' && value[2] == '\\')
}

func newRedactor(extra []string) (redactor, error) {
	r := redactor{rules: defaultRules[:len(defaultRules):len(defaultRules)]}
	for _, rule := range extra {
		re, err := regexp.Compile(rule)
		if err != nil {
			return r, err
		}
		r.rules = append(r.rules, maskRule{re: re})
	}
	return r, nil
}

func (r redactor) text(s string) string {
	lower, digits := strings.ToLower(s), longestNumber(s)
	for _, rule := range r.rules {
		if rule.mayMatch(lower, digits) {
			s = r.apply(rule, s)
		}
	}
	return s
}

func (rule maskRule) mayMatch(lower string, digits int) bool {
	return digits >= rule.digits && (rule.needs == nil || slices.ContainsFunc(rule.needs, func(part string) bool { return strings.Contains(lower, part) }))
}

func (r redactor) apply(rule maskRule, s string) string {
	switch {
	case r.contact != nil && rule.contact:
		with := rule.with
		rule.with = func(m []string) string {
			if with != nil && with(m) == m[0] {
				return m[0]
			}
			if parts := assignment.FindStringSubmatch(m[0]); parts != nil {
				return m[0][:len(m[0])-len(parts[2])] + r.contactValue(strings.Trim(parts[2], `\"';`))
			}
			return r.contact(m[0])
		}
	case rule.with == nil:
		return rule.re.ReplaceAllString(s, r.hidden())
	case r.mark != "":
		with := rule.with
		rule.with = func(m []string) string { return strings.ReplaceAll(with(m), masked, r.mark) }
	}
	return rule.replace(s)
}

// longestNumber counts the digits of the longest number, which may be written
// in groups.
func longestNumber(s string) int {
	longest, digits, gap := 0, 0, 0
	for i := range len(s) {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			digits, gap = digits+1, 0
			longest = max(longest, digits)
		case (c == ' ' || c == '-' || c == '.') && gap == 0:
			gap++
		default:
			digits = 0
		}
	}
	return longest
}

func (rule maskRule) replace(s string) string {
	var out strings.Builder
	last := 0
	for _, at := range rule.re.FindAllStringSubmatchIndex(s, -1) {
		groups := make([]string, len(at)/2)
		for i := range groups {
			if at[2*i] >= 0 {
				groups[i] = s[at[2*i]:at[2*i+1]]
			}
		}
		out.WriteString(s[last:at[0]])
		out.WriteString(rule.with(groups))
		last = at[1]
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

var secretField = regexp.MustCompile(`(?i)(?:(?:` + secretNames + `|credential|authorization|cookie)` + secretEnding +
	`|x-auth|密码|口令|令牌|密钥|phone(?:[_-]?number)?|mobile|e[_-]?mail)$`)

// Headers are also logged as pairs, with the name beside the value.
var secretHeader = regexp.MustCompile(`(?i)^(?:(?:proxy-)?authorization|(?:set-)?cookie|x-auth|[a-z0-9-]*-(?:api-?key|token|secret))$`)

// hiddenField decides by the name of a field whether its value is withheld.
func hiddenField(name string, value any) bool {
	if strings.EqualFold(name, "pass") { // the word is also a test result
		text, ok := value.(string)
		return ok && text != ""
	}
	return secretField.MatchString(name) && !harmlessValue(name, value)
}

func harmlessValue(name string, value any) bool {
	switch v := value.(type) {
	case string:
		return harmless(name, v)
	case json.Number, float64, int, int64:
		return harmless(name, asText(v))
	case map[string]any: // {"tokens":{"input":12,"output":7}}
		for _, item := range v {
			if !harmlessValue(name, item) {
				return false
			}
		}
		return len(v) > 0
	}
	return false
}

func (r redactor) clean(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, val := range v {
			if hiddenField(key, val) {
				v[key] = r.hidden()
				if text := asText(val); r.contact != nil && contactField.MatchString(key) {
					v[key] = r.contactValue(text)
				}
			} else {
				v[key] = r.clean(val)
			}
		}
		// {"name":"Authorization","value":"Basic ..."}
		for _, key := range []string{"name", "key"} {
			if name, ok := v[key].(string); ok && v["value"] != nil && hiddenField(name, v["value"]) {
				v["value"] = r.hidden()
			}
		}
	case []any:
		hide := false
		for i, val := range v {
			name, isText := val.(string)
			if hide {
				v[i], hide = r.hidden(), false
				continue
			}
			hide = isText && secretHeader.MatchString(name)
			v[i] = r.clean(val)
		}
	case string:
		return r.text(v)
	case json.Number:
		if text := r.text(v.String()); text != v.String() {
			return text
		}
	}
	return value
}

// validCardNumber applies the Luhn check.
func validCardNumber(s string) bool {
	sum, double := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		d := int(s[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum, double = sum+d, !double
	}
	return sum%10 == 0
}

// validIdentityNumber checks the last character as GB 11643 defines it.
func validIdentityNumber(s string) bool {
	sum, weight := 0, 1
	for i := 16; i >= 0; i-- {
		weight = weight * 2 % 11
		sum += int(s[i]-'0') * weight
	}
	return "10X98765432"[sum%11] == strings.ToUpper(s[17:])[0]
}
