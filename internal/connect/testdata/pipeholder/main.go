// Command pipeholder is a fake agent that leaves a helper behind: it writes
// numbered lines, starts a sleeping copy of itself that inherits stdout and
// stderr, writes the helper's pid to a file and exits. It also plays the
// stranger a reused process number may name.
//
//	pipeholder agent -pid FILE [-lines N] [-width W] [-group] [-session] [-stdin] [-go FILE] [-exit CODE]
//	pipeholder stranger FILE   starts "pair FILE" detached and exits
//	pipeholder pair FILE       starts a child, writes "<own pid> <child pid>", sleeps
//	pipeholder sleep
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const nap = 2 * time.Minute

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "agent":
		agent(os.Args[2:])
	case "stranger":
		c := self("pair", os.Args[2])
		detach(c, true)
		check(c.Start())
	case "pair":
		c := self("sleep")
		check(c.Start())
		report(os.Args[2], fmt.Sprintf("%d %d", os.Getpid(), c.Process.Pid))
		time.Sleep(nap)
	case "sleep":
		time.Sleep(nap)
	default:
		os.Exit(2)
	}
}

func agent(args []string) {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	pidFile := fs.String("pid", "", "where to write the helper's pid")
	lines := fs.Int("lines", 1, "lines to write")
	width := fs.Int("width", 0, "padding of each line")
	group := fs.Bool("group", false, "start the helper in its own process group")
	session := fs.Bool("session", false, "start the helper in its own session")
	stdin := fs.Bool("stdin", false, "let the helper inherit stdin too")
	goFile := fs.String("go", "", "exit only once this file exists")
	code := fs.Int("exit", 0, "exit code")
	_ = fs.Parse(args)

	c := self("sleep")
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if *stdin {
		c.Stdin = os.Stdin
	}
	if *group || *session {
		detach(c, *session)
	}
	check(c.Start())
	for i := range *lines {
		fmt.Printf("line %d %s\n", i, strings.Repeat("x", *width))
	}
	report(*pidFile, fmt.Sprint(c.Process.Pid))
	for *goFile != "" {
		if _, err := os.Stat(*goFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	os.Exit(*code)
}

func self(args ...string) *exec.Cmd {
	exe, err := os.Executable()
	check(err)
	return exec.Command(exe, args...)
}

// report writes the file in one step, so a reader never sees half of it.
func report(path, text string) {
	check(os.WriteFile(path+".tmp", []byte(text), 0o600))
	check(os.Rename(path+".tmp", path))
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
