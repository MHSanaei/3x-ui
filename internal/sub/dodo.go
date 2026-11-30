package sub

import "regexp"

// DoDo clients identify themselves as DoDoApp/<version>, with an optional
// "(platform; model)" suffix on Android.
var dodoUserAgentRegex = regexp.MustCompile(`(?i)^dodoapp/`)

// IsDodoClient checks if the client user-agent identifies as DoDo.
func IsDodoClient(userAgent string) bool {
	return dodoUserAgentRegex.MatchString(userAgent)
}
