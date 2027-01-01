package main

import (
	"fmt"
	"os"

	"go.kenn.io/roborev/internal/skills"
)

func main() {
	if err := skills.WriteDerivedSkillFiles("."); err != nil {
		fmt.Fprintf(os.Stderr, "generate derived skills: %v\n", err)
		os.Exit(1)
	}
	if err := skills.WriteShippedFiles("."); err != nil {
		fmt.Fprintf(os.Stderr, "list shipped skill files: %v\n", err)
		os.Exit(1)
	}
}
