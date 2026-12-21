// SPDX-License-Identifier: MIT

// Command sharedchan shares a Go channel with a sandbox. Go creates a
// gostd.Chan[Event] and grants it as "inbox". The script's onSave sends an event
// into it, and a Go goroutine reads the other end. The program prints what Go
// received and the "ajar:go/granted" declarations for the grant.
//
//	go run ./examples/sharedchan -saves 3
package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

//go:embed scripts
var scripts embed.FS

// Event is the element type of the shared channel.
type Event struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
}

// app is a sandbox with inbox granted to it, and the Go goroutine that reads
// inbox until it closes.
type app struct {
	sb       sandbox.Sandbox
	inbox    *gostd.Chan[Event]
	grant    map[string]any
	received chan []Event
}

func start(ctx context.Context) (*app, error) {
	sub, err := fs.Sub(scripts, "scripts")
	if err != nil {
		return nil, err
	}
	inbox := gostd.NewChan[Event](256)
	grant := map[string]any{"inbox": inbox}
	sb, err := sandbox.New(sandbox.Config{
		Source:  source.FS(sub),
		Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{Grant: grant})},
	})
	if err != nil {
		return nil, err
	}
	if err := sb.Load(ctx, "main.js"); err != nil {
		sb.Close()
		return nil, err
	}
	a := &app{sb: sb, inbox: inbox, grant: grant, received: make(chan []Event, 1)}
	go func() {
		var evs []Event
		for {
			ev, ok := inbox.Recv(context.Background())
			if !ok {
				break
			}
			evs = append(evs, ev)
		}
		a.received <- evs
	}()
	return a, nil
}

// save calls the script's onSave with a document whose id is id.
func (a *app) save(ctx context.Context, id any) error {
	doc, err := json.Marshal(map[string]any{"id": id})
	if err != nil {
		return err
	}
	_, err = a.sb.Call(ctx, "onSave", doc)
	return err
}

// stop closes the sandbox and the channel and returns every event Go received.
func (a *app) stop() []Event {
	a.sb.Close()
	a.inbox.Close()
	return <-a.received
}

func main() {
	saves := flag.Int("saves", 3, "number of documents to save")
	flag.Parse()
	ctx := context.Background()
	a, err := start(ctx)
	if err != nil {
		log.Fatal(err)
	}
	for id := 1; id <= *saves; id++ {
		if err := a.save(ctx, id); err != nil {
			a.stop()
			log.Fatal(err)
		}
	}
	evs := a.stop()
	for _, ev := range evs {
		fmt.Printf("Go received %+v\n", ev)
	}
	fmt.Print(gostd.GrantedDTS(a.grant))
	fmt.Printf("sharedchan: %d saves, %d events received in Go\n", *saves, len(evs))
}
