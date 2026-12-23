package main

import (
	"fmt"
	"os"
)

var version, commit string

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-version" {
		fmt.Printf("Sub2API %s (commit: %s, built: mock)\n", version, commit)
		return
	}
	slot := os.Getenv("SUB2API_DOCKER_UPDATE_EXECUTABLE")
	if slot == "" {
		slot = "bundled"
	}
	fmt.Println(version)
	fmt.Println(slot)
}
