package sample

// cx cyclo=1 cog=0 nest=0
func plain(a int) int {
	return a + 1
}

// cx cyclo=4 cog=6 nest=3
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

// cx cyclo=4 cog=4 nest=1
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

// cx cyclo=5 cog=4 nest=1
func logic(a, b, c, d bool) bool {
	if a && b || c && d {
		return true
	}
	return false
}

// cx cyclo=4 cog=2 nest=0
func seq(a, b, c, d bool) bool {
	return a && b && c || d
}

// cx cyclo=3 cog=1 nest=1
func kind(n int) string {
	switch n {
	case 1:
		return "one"
	case 2:
		return "two"
	default:
		return "many"
	}
}

// cx cyclo=2 cog=2 nest=1
func fact(n int) int {
	if n <= 1 {
		return 1
	}
	return n * fact(n-1)
}

// cx cyclo=4 cog=7 nest=3
func find(grid [][]int) bool {
outer:
	for _, row := range grid {
		for _, v := range row {
			if v < 0 {
				break outer
			}
		}
	}
	return false
}

// cx cyclo=2 cog=1 nest=1
func outer(xs []int) int {
	// cx cyclo=3 cog=3 nest=2
	inner := func(x int) int {
		if x > 0 {
			for x > 10 {
				x--
			}
		}
		return x
	}
	if len(xs) == 0 {
		return 0
	}
	return inner(xs[0])
}

// cx cyclo=3 cog=5 nest=3
func each(xs []int, f func(int)) {
	run(func() {
		for _, x := range xs {
			if x > 0 {
				f(x)
			}
		}
	})
}

// cx cyclo=3 cog=1 nest=1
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

// cx cyclo=4 cog=3 nest=2
func describe(v any) string {
	switch t := v.(type) {
	case int:
		if t > 0 {
			return "pos"
		}
		return "int"
	case string:
		return t
	}
	return "other"
}

type tree struct{}

// cx cyclo=2 cog=2 nest=1
func (t *tree) depth(n int) int {
	if n == 0 {
		return 0
	}
	return t.depth(n - 1)
}

// cx cyclo=1 cog=0 nest=0
func Close(fd int) error {
	return nil
}

type file struct{ fd int }

// a call of the free function of the same name is not recursion
// cx cyclo=1 cog=0 nest=0
func (f *file) Close() error {
	return Close(f.fd)
}

// a binary node without a logical operator inside an operand does not end the sequence
// cx cyclo=3 cog=1 nest=0
func prevIs(s []byte, i int, ok bool) bool {
	return i > 0 && s[i-1] == 'x' && ok
}

// a closure in a loop's clause is header, not nested inside the loop
// cx cyclo=3 cog=3 nest=2
func headerClosure(n int) int {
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
