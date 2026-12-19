package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/KomeiDiSanXian/remilia/v2/plugin/wasm/sdk"
)

func main() {
	out := flag.String("out", "plugin.wasm", "output path for the built WASM guest module")
	flag.Parse()
	if err := sdk.WriteModule(*out, guestModule()); err != nil {
		fmt.Fprintln(os.Stderr, "build echo:", err)
		os.Exit(1)
	}
	fmt.Printf("built %s (plugin echo)\n", *out)
}
