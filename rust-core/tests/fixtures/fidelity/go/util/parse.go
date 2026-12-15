package util

import "strconv"

// ParseAmount reads an amount, zero on error.
func ParseAmount(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return Clamp(n)
}
