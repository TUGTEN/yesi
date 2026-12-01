package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("yesid 0.1.0-dev")
		return
	}
	fmt.Fprintln(os.Stderr, "yesid: daemon wiring is not yet installed")
	os.Exit(2)
}
