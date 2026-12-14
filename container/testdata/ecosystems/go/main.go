// Command gopkg prints the DNS namespace UUID, so the build needs the module the
// project requires.
package main

import (
	"fmt"

	"github.com/google/uuid"
)

func main() {
	fmt.Println(uuid.NameSpaceDNS)
}
