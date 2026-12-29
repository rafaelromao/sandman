//go:build ignore

package main

import "path/filepath"

// Another command of this directory declares both names with other values.
const folder = ".sandman"

const own = "batches"

func main() {
	println(filepath.Join(folder, "task.md")) // built
	println(filepath.Join(own, "task.md"))
	println(inside("runs"))
}

func inside(folder string) string {
	return filepath.Join(folder, "task.md")
}
