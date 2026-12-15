package main

// a dot import of a package path inside the module that no directory holds: only its
// exported names may come from it
import . "example.com/app/dotgone"

func dotted(xs []int) int {
	return Faded() + len(xs) + helper()
}

func helper() int {
	return 0
}
