package prices

import "strings"

// Normalize turns a provider/model identifier into its canonical matching form:
// lower-case, leading '~' dropped, portion after the last '/' kept, ':suffix' dropped,
// trailing '-latest', '-YYYY-MM-DD' or '-YYYYMMDD' dropped, and '.'/'_' replaced with '-'.
func Normalize(model string) string {
	s := strings.ToLower(model)
	s = strings.TrimPrefix(s, "~")
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	s = trimReleaseSuffix(s)
	s = strings.NewReplacer(".", "-", "_", "-").Replace(s)
	return s
}

func trimReleaseSuffix(s string) string {
	switch {
	case strings.HasSuffix(s, "-latest"):
		return strings.TrimSuffix(s, "-latest")
	case len(s) > 11 && s[len(s)-11] == '-' && isDigits(s[len(s)-10:len(s)-6]) && s[len(s)-6] == '-' && isDigits(s[len(s)-5:len(s)-3]) && s[len(s)-3] == '-' && isDigits(s[len(s)-2:]):
		return s[:len(s)-11]
	case len(s) > 9 && s[len(s)-9] == '-' && isDigits(s[len(s)-8:]):
		return s[:len(s)-9]
	default:
		return s
	}
}

// trimSnapshotSuffix strips a trailing -NNNN (MMDD or YYMM snapshot tag) when present.
func trimSnapshotSuffix(s string) (string, bool) {
	if len(s) > 5 && s[len(s)-5] == '-' && isDigits(s[len(s)-4:]) {
		return s[:len(s)-5], true
	}
	return s, false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
