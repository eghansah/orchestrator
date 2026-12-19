// Command probe resolves os.Args[1] with Go's own resolver and prints the
// result, as a statically linked Go program in a container would.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := (&net.Resolver{PreferGo: true}).LookupHost(ctx, os.Args[1])
	if err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	fmt.Println("OK", ips[0])
}
