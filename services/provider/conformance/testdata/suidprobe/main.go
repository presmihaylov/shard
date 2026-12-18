// Command suidprobe prints the effective uid it runs as, which a setuid-root copy of it raises to 0 for any caller.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Printf("euid %d\n", os.Geteuid())
}
