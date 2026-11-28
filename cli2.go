package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"
)

func secretCmd(path string, args []string) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list", "ls":
		names := secretNames()
		if len(names) == 0 {
			fmt.Println("no secrets yet. Add one: cronhop secret set NAME, then use {{secret.NAME}} in a job")
		}
		for _, n := range names {
			fmt.Println(n)
		}
		return nil
	case "set":
		if len(args) != 2 {
			return errors.New("usage: cronhop secret set NAME   (the value is read from the terminal or stdin)")
		}
		v, err := readValue("Value for " + args[1] + ": ")
		if err != nil {
			return err
		}
		if err := setSecret(args[1], v); err != nil {
			return err
		}
		fmt.Printf("saved. Use it in a job as {{secret.%s}}\n", args[1])
		return nil
	case "rm", "delete":
		if len(args) != 2 {
			return errors.New("usage: cronhop secret rm NAME")
		}
		return deleteSecret(args[1])
	case "lift":
		names, err := liftConfigSecrets(path)
		if err != nil {
			return err
		}
		if len(names) == 0 {
			fmt.Println("no credentials written straight into jobs; nothing to move")
		}
		for _, n := range names {
			fmt.Printf("moved a credential into the secret %s\n", n)
		}
		return nil
	}
	return errors.New("usage: cronhop secret [list | set NAME | rm NAME | lift]")
}

// readValue reads one line without echoing it when stdin is a terminal.
func readValue(prompt string) (string, error) {
	tty := false
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		tty = true
		fmt.Fprint(os.Stderr, prompt)
		stty := func(arg string) {
			c := exec.Command("stty", arg)
			c.Stdin = os.Stdin
			c.Run()
		}
		stty("-echo")
		defer func() { stty("echo"); fmt.Fprintln(os.Stderr) }()
	}
	line, err := bufio.NewReader(io.LimitReader(os.Stdin, 64<<10)).ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if tty || !errors.Is(err, io.EOF) {
			return "", err
		}
		return "", errors.New("no value on stdin")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func exportCmd(path string, args []string) error {
	b, notes, err := exportConfig(path)
	if err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Fprintln(os.Stderr, "note:", n)
	}
	if len(args) == 0 || args[0] == "-" {
		_, err = os.Stdout.Write(b)
		return err
	}
	if err := os.WriteFile(args[0], b, 0o600); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "exported to", args[0])
	return nil
}

func systemCmd() error {
	crons := systemCrons()
	if len(crons) == 0 {
		fmt.Println("no system cron jobs on this machine")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SOURCE\tUSER\tSCHEDULE\tCOMMAND\tNEXT")
	now := time.Now()
	for _, c := range crons {
		next := "-"
		if !c.Next.IsZero() {
			next = "in " + ago(c.Next.Sub(now))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", c.Source, orDefault(c.User, "-"), c.Schedule, truncate(c.Command, 50), next)
	}
	fmt.Fprintln(w, "\nThese run under the system's cron, not cronhop. Move yours over in the dashboard (System cron).")
	return w.Flush()
}

func tailnetCmd(ctx context.Context, path string, args []string) error {
	sub := "status"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	set := func(on bool) error {
		return updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) {
			g.Tailnet = on
			return jobs, nil
		})
	}
	switch sub {
	case "status":
		i := readTailnetInfo()
		g := readGlobals(path)
		fmt.Printf("tailnet: %s\ndevice:  %s\n", map[bool]string{true: "on", false: "off"}[g.Tailnet], orDefault(i.Name, tailnetNodeName(g)))
		if g.Tailnet {
			fmt.Printf("state:   %s\n", orDefault(i.State, "not started (is the cronhop service running?)"))
		}
		if i.DNS != "" {
			fmt.Printf("address: http://%s\n", i.DNS)
		}
		if i.AuthURL != "" {
			fmt.Printf("sign in: %s\n", i.AuthURL)
		}
		if i.Error != "" {
			fmt.Printf("error:   %s\n", i.Error)
		}
		return nil
	case "up":
		fs := flag.NewFlagSet("tailnet up", flag.ContinueOnError)
		key := fs.Bool("authkey", false, "read a Tailscale auth key from stdin (for servers without a browser)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *key {
			v, err := readValue("Auth key: ")
			if err != nil {
				return err
			}
			if !strings.HasPrefix(v, "tskey-") {
				return errors.New("a Tailscale auth key starts with tskey-")
			}
			if err := setSecret("TS_AUTHKEY", v); err != nil {
				return err
			}
		}
		if err := set(true); err != nil {
			return err
		}
		fmt.Println("tailnet on; the cronhop service joins within a few seconds...")
		shown := ""
		for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); {
			i := readTailnetInfo()
			switch {
			case i.State == "running":
				fmt.Printf("joined as %s (http://%s)\n", i.Name, i.DNS)
				return nil
			case i.AuthURL != "" && i.AuthURL != shown:
				shown = i.AuthURL
				fmt.Println("Sign in to add this machine to your tailnet:\n  " + i.AuthURL)
			case i.State == "error":
				return errors.New(i.Error)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
			}
		}
		fmt.Println("still not joined. Is the service running (cronhop install, or brew services start cronhop)? Check: cronhop tailnet status")
		return nil
	case "down":
		if err := set(false); err != nil {
			return err
		}
		fmt.Println("tailnet off. To remove this machine for good, delete it in the Tailscale admin console.")
		return nil
	}
	return errors.New("usage: cronhop tailnet [status | up [--authkey] | down]")
}
