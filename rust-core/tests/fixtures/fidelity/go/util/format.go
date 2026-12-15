package util

import "strconv"

// FormatAmount renders an amount in cents.
func FormatAmount(n int) string {
	return strconv.Itoa(n/100) + "." + pad(n%100)
}

func pad(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}
