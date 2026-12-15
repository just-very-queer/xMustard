package oracle

func plain(a int) int {
	return a + 1
}

func nested(xs []int) int {
	n := 0
	for _, x := range xs {
		if x > 0 {
			for i := 0; i < x; i++ {
				n += i
			}
		}
	}
	return n
}

func grade(n int) string {
	if n > 90 {
		return "a"
	} else if n > 80 {
		return "b"
	} else if n > 70 {
		return "c"
	} else {
		return "d"
	}
}

func logic(a, b, c, d bool) bool {
	if a && b || c && d {
		return true
	}
	return false
}

func seq(a, b, c, d bool) bool {
	return a && b && c || d
}

func kind(n int) string {
	switch n {
	case 1:
		return "one"
	case 2, 3:
		return "few"
	default:
		return "many"
	}
}

func fact(n int) int {
	if n <= 1 {
		return 1
	}
	return n * fact(n-1)
}

func find(grid [][]int) bool {
outer:
	for _, row := range grid {
		for _, v := range row {
			if v < 0 {
				break outer
			}
			if v == 0 {
				continue outer
			}
		}
	}
	return false
}

func each(xs []int, f func(int)) {
	run(func() {
		for _, x := range xs {
			if x > 0 && x < 10 {
				f(x)
			}
		}
	})
}

func pick(a, b chan int) int {
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v
	default:
		return 0
	}
}

func describe(v any) string {
	switch t := v.(type) {
	case int:
		if t > 0 {
			return "pos"
		} else {
			return "neg"
		}
	case string:
		return t
	}
	return "other"
}

func deep(xs [][]int) int {
	n := 0
	for _, row := range xs {
		for _, v := range row {
			switch {
			case v > 0 && v%2 == 0:
				n++
			case v < 0 || v > 100:
				n--
			}
		}
	}
	return n
}

func run(f func()) { f() }

func previs(s []byte, i int, ok bool) bool {
	return i > 0 && s[i-1] == 'x' && ok
}

func header(n int, first func(func() int) int) int {
	t := 0
	for i := first(func() int {
		if n > 0 {
			return 1
		}
		return 0
	}); i < n; i++ {
		t++
	}
	return t
}
