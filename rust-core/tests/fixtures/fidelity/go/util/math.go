package util

// Clamp keeps an amount non-negative.
func Clamp(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// Sum adds amounts.
func Sum(xs ...int) int {
	t := 0
	for _, x := range xs {
		t += x
	}
	return Clamp(t)
}
