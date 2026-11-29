package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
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

func fleetCmd(ctx context.Context, path string, args []string) error {
	sub := "status"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	setRole := func(role string) error {
		return updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) {
			g.Fleet, g.Tailnet = role, false
			return jobs, nil
		})
	}
	role := readGlobals(path).fleetRole()
	switch sub {
	case "status":
		i := readFleetInfo()
		fmt.Printf("role:   %s\n", orDefault(role, "off (cronhop fleet join, or cronhop fleet controller)"))
		if role == "member" {
			switch {
			case i.Role != "member":
				fmt.Println("state:  not started (is the cronhop service running?)")
			case i.Error != "":
				fmt.Println("error: ", i.Error)
			case i.Via == "tailscale":
				fmt.Printf("via:    Tailscale, as %s. Your controller finds it on your tailnet.\n", i.Name)
			case i.Via == "tailcat":
				fmt.Printf("via:    tailcat (no Tailscale here)\npaired: %v\n", i.Paired)
				if !i.Paired {
					fmt.Printf("address (keep it private): %s\n", i.Address)
				}
			default:
				fmt.Println("state: ", i.State)
			}
		}
		if role == "controller" {
			peers, err := fleetPeers(ctx)
			if err != nil {
				return err
			}
			if len(peers) == 0 {
				fmt.Println("no machines yet. On each one run: cronhop fleet join")
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "MACHINE\tVIA\tSTATE")
			for _, p := range peers {
				state := map[bool]string{true: "online", false: "offline"}[p.Online]
				if p.Error != "" {
					state = p.Error
				}
				fmt.Fprintf(w, "%s\t%s\t%s\n", p.Name, p.Via, state)
			}
			w.Flush()
		}
		return nil
	case "controller":
		if err := setRole("controller"); err != nil {
			return err
		}
		fmt.Println("this machine is now the fleet's controller. Its dashboard shows every machine that joins.\n" +
			"Machines on your Tailscale network show up by themselves; for others: cronhop fleet add <address>")
		return nil
	case "join":
		yes := len(args) > 0 && (args[0] == "--yes" || args[0] == "-y")
		if err := setRole("member"); err != nil {
			return err
		}
		fmt.Println("joining the fleet; the cronhop service sets it up within a few seconds...")
		for end := time.Now().Add(time.Minute); time.Now().Before(end); {
			i := readFleetInfo()
			if i.Role == "member" && i.State == "ready" {
				if i.Via == "tailscale" {
					fmt.Printf("ready on Tailscale as %s.\n", i.Name)
					return offerControllers(ctx, path, yes)
				} else {
					fmt.Printf("ready. On your controller, add this machine with (keep the address private):\n  cronhop fleet add %s\nor paste it in the dashboard: Settings → Fleet → Add machine.\n", i.Address)
				}
				return nil
			}
			if i.Role == "member" && i.State == "error" {
				return errors.New(i.Error)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
			}
		}
		fmt.Println("not ready yet. Is the service running (cronhop install, or brew services start cronhop)? Check: cronhop fleet")
		return nil
	case "add":
		if len(args) < 1 || len(args) > 2 {
			return errors.New("usage: cronhop fleet add <address> [name]   (the address comes from `cronhop fleet join` on that machine)")
		}
		if role == "member" {
			return errors.New("this machine is a member; only the controller adds machines")
		}
		if role == "" {
			if err := setRole("controller"); err != nil {
				return err
			}
			fmt.Println("this machine is now the fleet's controller")
		}
		name := ""
		if len(args) == 2 {
			name = args[1]
		}
		fmt.Println("pairing...")
		name, err := addMachine(ctx, args[0], name)
		if err != nil {
			return err
		}
		fmt.Printf("added %s. Pick it in the dashboard's sidebar.\n", name)
		return nil
	case "scan":
		if role != "controller" {
			return errNotController()
		}
		fmt.Println("looking at your tailnet...")
		peers, err := fleetPeers(ctx)
		if err != nil {
			return err
		}
		for _, p := range peers {
			if p.Error != "" {
				fmt.Printf("%s runs cronhop but doesn't let this machine in: %s\n", p.Name, p.Error)
			}
		}
		cands, err := fleetCandidates(ctx)
		if err != nil {
			return err
		}
		if len(cands) == 0 {
			fmt.Println("every Linux and Mac device on your tailnet is in the fleet.")
			return nil
		}
		fmt.Println("\nNot in the fleet yet. To add one, run its command on it:")
		for _, c := range cands {
			state := ""
			if !c.Online {
				state = ", offline"
			}
			fmt.Printf("\n  %s (%s%s)\n    %s\n", c.Name, c.OS, state, c.Command)
		}
		return nil
	case "port":
		if len(args) == 0 {
			fmt.Println(fleetPort())
			return nil
		}
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 1 || n > 65535 {
			return errors.New("usage: cronhop fleet port <1-65535>   (use the same port on every machine in the fleet)")
		}
		if err := portFree(ctx, args[0]); err != nil {
			return err
		}
		if err := setFleetPort(path, n); err != nil {
			return err
		}
		fmt.Printf("fleet port is now %d. Set the same on every machine in the fleet, and in your Tailscale rule (cronhop fleet acl).\n", n)
		return nil
	case "acl":
		// The Tailscale policy for a dedicated controller tag. Members are tag:server unless told otherwise.
		member := "tag:server"
		if len(args) > 0 {
			member = args[0]
		}
		fmt.Println(fleetACL(member, fleetPort()))
		return nil
	case "rm", "remove":
		if len(args) != 1 {
			return errors.New("usage: cronhop fleet rm <name>")
		}
		return removeMachine(args[0])
	case "allow":
		// Over Tailscale, who besides this machine's owner may manage it: logins and tag:name (tagged devices have no owner).
		g := readGlobals(path)
		if len(args) == 0 {
			if len(g.TailnetAllow) == 0 {
				fmt.Println("only this machine's Tailscale owner. Add more: cronhop fleet allow <login or tag:name>")
			}
			for _, a := range g.TailnetAllow {
				fmt.Println(a)
			}
			return nil
		}
		err := updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) {
			for _, a := range args {
				if a = strings.TrimSpace(a); a != "" && !slices.Contains(g.TailnetAllow, a) {
					g.TailnetAllow = append(g.TailnetAllow, a)
				}
			}
			return jobs, nil
		})
		if err != nil {
			return err
		}
		fmt.Printf("allowed: %s. Your controller sees this machine within a minute.\n", strings.Join(args, ", "))
		return nil
	case "leave":
		if err := setRole(""); err != nil {
			return err
		}
		fmt.Println("this machine left the fleet.")
		return nil
	case "reset":
		if err := resetMember(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Println("new address made; the old one and its controller no longer get in. See it with: cronhop fleet")
		return nil
	}
	return errors.New("usage: cronhop fleet [status | join [--yes] | controller | scan | port [number] | acl [member-tag] | add <address> [name] | rm <name> | allow [<login or tag:name>] | leave | reset]")
}

// offerControllers looks for controllers on the tailnet and offers to let in each one that can't connect yet.
func offerControllers(ctx context.Context, path string, yes bool) error {
	fmt.Println("looking for cronhop controllers on your tailnet...")
	allow := readGlobals(path).TailnetAllow
	found, err := findControllers(ctx, allow)
	if err != nil {
		return err
	}
	addKnocks := func() { found = withKnocks(found, allow) }
	addKnocks()
	if len(found) == 0 {
		fmt.Println("none answered yet; waiting up to a minute for your controller to look in...")
		for end := time.Now().Add(75 * time.Second); len(found) == 0 && time.Now().Before(end); {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
			}
			addKnocks()
		}
	}
	if len(found) == 0 {
		fmt.Println("none found. Check that:\n" +
			"  - one machine is the controller (`cronhop fleet controller` on the one whose dashboard you use), running cronhop 0.11 or newer;\n" +
			"  - your Tailscale access rules let this machine reach it on port " + fleetPort() + ".\n" +
			"Then run `cronhop fleet join` again. Or skip the search: the controller lists this machine under Settings → Fleet\n" +
			"with the exact `cronhop fleet allow ...` to run here. For a Tailscale rule and a controller tag, see: cronhop fleet acl")
		return nil
	}
	tty := false
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		tty = true
	}
	in := bufio.NewReader(os.Stdin)
	for _, c := range found {
		if c.Allowed {
			fmt.Printf("controller %s can already manage this machine; it shows up there within a minute.\n", c.Name)
			continue
		}
		ok := yes
		if !yes {
			if !tty {
				fmt.Printf("controller %s can't manage this machine yet. To let it in: cronhop fleet allow %s\n", c.Name, c.Allow)
				continue
			}
			fmt.Printf("found controller %s. Let it manage this machine (allows %s)? [Y/n] ", c.Name, c.Allow)
			line, _ := in.ReadString('\n')
			a := strings.ToLower(strings.TrimSpace(line))
			ok = a == "" || a == "y" || a == "yes"
		}
		if !ok {
			fmt.Printf("skipped. Later: cronhop fleet allow %s\n", c.Allow)
			continue
		}
		if err := setAllowed(path, c.Allow, true); err != nil {
			return err
		}
		fmt.Printf("allowed %s. This machine shows up on %s within a minute.\n", c.Allow, c.Name)
		if strings.HasPrefix(c.Allow, "tag:") {
			fmt.Printf("note: every device tagged %s can manage this machine now.\n", c.Allow)
		}
	}
	return nil
}
