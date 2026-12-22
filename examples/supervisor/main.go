// SPDX-License-Identifier: MIT

// Command supervisor runs an actor in a child process and restarts it when
// the child ends. An actor that hangs poisons its sandbox at its deadline.
// With a delegated cgroup v2 to put the child in, the actor also runs under
// a 64 MiB memory limit, and one that leaks memory is killed by the kernel.
// Either way the supervisor reads why the child ended from Exit, starts a
// new one, and restores the actor's last acknowledged state into it.
//
// Run it with -cgroup-parent naming a delegated cgroup v2, or with
// AJAR_CGROUP_PARENT set, to see the memory kill. proc.Cgroup describes the
// delegation that needs, and scripts/cgroup-test.sh sets one up:
//
//	scripts/cgroup-test.sh -v ./examples/supervisor
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/JayJamieson/ajar/proc"
)

func main() {
	proc.Main(build)
	parent := flag.String("cgroup-parent", os.Getenv("AJAR_CGROUP_PARENT"), "a delegated cgroup v2 to put the actor's child process in")
	flag.Parse()

	msgs, s := demo(*parent)
	count, err := s.Run(context.Background(), inbox(msgs))
	if err != nil {
		log.Fatal(err)
	}
	reasons := make([]string, len(s.Restarts))
	for i, r := range s.Restarts {
		reasons[i] = r.String()
	}
	fmt.Printf("supervisor: %d messages, count %d, %d restarts (%s)\n", len(msgs), count, len(s.Restarts), strings.Join(reasons, ", "))
}

// demo returns the messages to send and the supervisor to send them to. The
// leak is sent only when there is a cgroup to stop it.
func demo(parent string) ([]string, *Supervisor) {
	s := &Supervisor{Log: os.Stdout, MaxStart: 5}
	msgs := []string{"add", "add", "hang", "add"}
	if parent != "" {
		s.Opts.Cgroup = &proc.Cgroup{Parent: parent, Memory: 64 << 20, CPUs: 1, Pids: 64}
		msgs = append(msgs, "leak", "add")
	}
	return msgs, s
}

func inbox(msgs []string) <-chan string {
	c := make(chan string, len(msgs))
	for _, m := range msgs {
		c <- m
	}
	close(c)
	return c
}
