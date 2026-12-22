// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
)

// The limits a child takes for those its flags leave out. A child running
// 1000 actors peaked at 51 MiB and 14 threads, so memory and pids allow
// about ten times that. It used 1.3 CPUs, the rest of one going to the
// garbage collector, and an allocation-heavy script ran 29% slower under 1
// CPU but no slower under 2.
const (
	defaultMemory = 512 << 20
	defaultCPUs   = 2
	defaultPids   = 128
)

// limits are ajar run's flags for running the script in a child process.
type limits struct {
	memory size
	cpus   float64
	pids   int64
	parent string
	child  bool // a flag was given, so the script runs in a child
}

func (l *limits) flags(fl *flag.FlagSet) {
	l.memory = defaultMemory
	fl.Var(&l.memory, "memory", "memory.max for the script's process, such as 256M or 2G")
	fl.Float64Var(&l.cpus, "cpus", defaultCPUs, "cpu.max for the script's process, in CPUs, such as 1.5")
	fl.Int64Var(&l.pids, "pids", defaultPids, "pids.max for the script's process: its threads and the processes it starts")
	fl.StringVar(&l.parent, "cgroup-parent", os.Getenv("AJAR_CGROUP_PARENT"), "the delegated cgroup v2 to make the script's cgroup in")
}

// set records whether any of l's flags was given.
func (l *limits) set(fl *flag.FlagSet) {
	fl.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "memory", "cpus", "pids", "cgroup-parent":
			l.child = true
		}
	})
}

// size is a byte count written as a number with an optional K, M or G
// suffix, each 1024 times the last, as in 512M or 2GiB. 0 means no limit.
type size int64

func (s *size) String() string { return formatSize(int64(*s)) }

func (s *size) Set(v string) error {
	num := strings.TrimSuffix(strings.TrimSuffix(strings.ToUpper(v), "B"), "I")
	shift := 0
	if n := len(num); n > 0 {
		switch num[n-1] {
		case 'K':
			shift = 10
		case 'M':
			shift = 20
		case 'G':
			shift = 30
		}
		if shift > 0 {
			num = num[:n-1]
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64>>shift {
		return fmt.Errorf("%q is not a size such as 256M", v)
	}
	*s = size(n << shift)
	return nil
}

func formatSize(n int64) string {
	for _, u := range []struct {
		shift int
		name  string
	}{{30, "GiB"}, {20, "MiB"}, {10, "KiB"}} {
		if n >= 1<<u.shift && n%(1<<u.shift) == 0 {
			return fmt.Sprintf("%d %s", n>>u.shift, u.name)
		}
	}
	return fmt.Sprintf("%d bytes", n)
}

// childParams is what the parent tells the child: where ajar.json is and
// what to run.
type childParams struct {
	Dir string    `json:"dir"`
	Run runParams `json:"run"`
}

// childBuilder builds the child's sandbox as ajar run would in process,
// except that console records cross to the parent, which prints them.
func childBuilder(opts []Option) proc.Builder {
	return func(params json.RawMessage) (sandbox.Config, error) {
		var p childParams
		if err := json.Unmarshal(params, &p); err != nil {
			return sandbox.Config{}, err
		}
		cfg, err := loadConfig(p.Dir)
		if err != nil {
			return sandbox.Config{}, err
		}
		var o options
		for _, opt := range opts {
			opt(&o)
		}
		c := &command{ctx: context.Background(), cfg: cfg, opts: &o}
		sc, err := c.sandboxConfig()
		if err != nil {
			return sandbox.Config{}, err
		}
		p.Run.edit(&sc)
		sc.Log = nil
		return sc, nil
	}
}

// newChild starts a child process that runs p, in a cgroup with l's limits.
func (c *command) newChild(p *runParams, l *limits) (sandbox.Sandbox, error) {
	parent := l.parent
	if parent == "" {
		var err error
		if parent, err = delegatedParent(); err != nil {
			return nil, err
		}
	}
	dir, err := filepath.Abs(c.cfg.dir)
	if err != nil {
		return nil, err
	}
	params, err := json.Marshal(childParams{Dir: dir, Run: *p})
	if err != nil {
		return nil, err
	}
	sb, err := proc.New(c.ctx, proc.Options{
		Params: params,
		Name:   "ajar",
		Log:    slog.New(&consoleHandler{stdout: c.stdout, stderr: c.stderr}),
		Stderr: c.stderr,
		Cgroup: &proc.Cgroup{Parent: parent, Memory: int64(l.memory), CPUs: l.cpus, Pids: l.pids},
	})
	if err != nil {
		return nil, err
	}
	return sb, nil
}

// runError prints err from ajar run's sandbox and returns the exit status.
// A child that died says how.
func (c *command) runError(sb sandbox.Sandbox, err error, l *limits) int {
	if child, ok := sb.(*proc.Sandbox); ok && errors.Is(err, proc.ErrExited) {
		<-child.Done()
		return c.died(child.Exit(), l)
	}
	return c.scriptError(err)
}

// died prints one line saying how the child ended and returns the exit
// status. A memory kill is 137, 128 plus SIGKILL, as a shell or Docker
// reports it. A pids death is the Go runtime giving up, not a kill, so it
// is 1 like any other death.
func (c *command) died(ex *proc.Exit, l *limits) int {
	switch ex.Reason {
	case proc.OutOfMemory:
		fmt.Fprintf(c.stderr, "ajar: killed: out of memory (memory.max %s)\n", formatSize(int64(l.memory)))
		return 137
	case proc.PidsLimit:
		fmt.Fprintf(c.stderr, "ajar: died: out of threads (pids.max %d): %s\n", l.pids, ex.Fatal)
	case proc.Crashed:
		fmt.Fprintf(c.stderr, "ajar: crashed (%s): %s\n", ex.State, ex.Fatal)
	default:
		fmt.Fprintf(c.stderr, "ajar: %s: %v\n", ex.Reason, ex.Err)
	}
	return 1
}
