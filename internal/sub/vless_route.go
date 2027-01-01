package sub

import (
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// xray reads the route from UUID bytes 6-7 and masks them before auth, so writing it into the 3rd group
// keeps the user match. Invalid input is returned unchanged.
func applyVlessRoute(id, route string) string {
	route = strings.TrimSpace(route)
	if route == "" {
		return id
	}
	n, err := strconv.Atoi(route)
	if err != nil || n < 0 || n > 65535 {
		return id
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return id
	}
	u[6] = byte(n >> 8)
	u[7] = byte(n)
	return u.String()
}

func hostVlessRoute(ep map[string]any) string {
	v, _ := ep["vlessRoute"].(string)
	return v
}
