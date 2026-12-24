// Command openaifake serves a JSON script as an OpenAI-compatible endpoint on a random
// loopback port, so the harness demo's model runs in a process of its own and stays out
// of the agent's memory numbers. It prints its base URL on the first line of stdout and
// writes one JSON line per request (model and size, no content) after it.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"xmustard/api-go/internal/openaifake"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "openaifake:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 2 {
		return fmt.Errorf("usage: openaifake <script.json>")
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		return err
	}
	script, err := openaifake.ParseScript(f)
	f.Close()
	if err != nil {
		return err
	}
	s, err := openaifake.Start(script)
	if err != nil {
		return err
	}
	defer s.Close()
	s.OnRequest = func(r openaifake.Request) {
		line, _ := json.Marshal(map[string]any{"model": r.Model, "bytes": len(r.Body), "messages": len(r.Messages())})
		fmt.Printf("%s\n", line)
	}
	fmt.Println(s.BaseURL())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	fmt.Printf("{\"unserved_turns\":%d}\n", s.Remaining())
	return nil
}
