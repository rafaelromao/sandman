//go:build ignore

package main

import "path/filepath"

const folder = "batches"

const own = ".sandman"

func main() {
	println(filepath.Join(folder, "task.md"))
	println(filepath.Join(own, "task.md")) // built
}
