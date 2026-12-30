//go:build !(js && wasm)

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "nemo/wasm must be built with GOOS=js GOARCH=wasm (see wasm/build.sh)")
	os.Exit(1)
}
