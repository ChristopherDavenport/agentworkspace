// Command peer is what the docker tests of a group run in a place, whose image need hold
// neither a server nor a client: it serves a text, fetches a URL or tries a connection.
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const patience = 3 * time.Second

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch args[0] {
	case "serve": // address, text
		l, err := net.Listen("tcp", args[1])
		if err != nil {
			return err
		}
		fmt.Println("listening")
		return http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, args[2]) }))
	case "get": // URL, through the proxy the environment names
		c := http.Client{Timeout: 4 * patience}
		resp, err := c.Get(args[1])
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		fmt.Println(resp.StatusCode, string(b))
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		return err
	case "dial": // address
		c, err := net.DialTimeout("tcp", args[1], patience)
		if err != nil {
			return err
		}
		return c.Close()
	case "addrs": // the machine's addresses, one a line
		as, err := net.InterfaceAddrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() {
				fmt.Println(n.IP)
			}
		}
		return err
	}
	return fmt.Errorf("unknown command %q", args[0])
}
