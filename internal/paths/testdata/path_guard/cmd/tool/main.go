package main

import (
	. "path/filepath"

	"example.com/planted/names"
)

func main() {
	println(Join(names.Folder, "task.md")) // built
}
