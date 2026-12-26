package main

// CLI: an endpoint's presence and shift (issue #468, SPEC-0022 REQ-7, REQ-2).
//
//	switchboard endpoint clock-in  REF [--until T]   the human clocks the agent in
//	switchboard endpoint clock-out REF [--until T]   the human clocks the agent out
//	switchboard endpoint presence  REF               is it in or out, by what, until when
//	switchboard endpoint shift     REF [EXPR|--clear] set or clear its standing shift
//
// Each wraps one owner-only operator route. An override set here has no cap, unlike the agent's
// clock_in, and the agent's own clock_in or clock_out cannot end it: the human clears it, or sets
// presence again. `--until T` is an RFC 3339 time, or a duration from now such as 90m. A shift is
// written as `TZ=America/Los_Angeles Mon-Fri 09:00-13:00`; without a TZ= prefix it is read in UTC.
//
// Governing: ADR-0027, SPEC-0022 REQ-7 "Operator Presence Controls", REQ-2 "Shift Schedule",
// SPEC-0035 REQ "CLI Parity".

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// presenceView mirrors the API's presence shape.
type presenceView struct {
	Slug          string  `json:"slug"`
	Presence      string  `json:"presence"`
	Source        string  `json:"source"`
	Until         *string `json:"until"`
	Shift         *string `json:"shift"`
	Override      string  `json:"override"`
	OverrideUntil *string `json:"override_until"`
	Pending       int     `json:"pending"`
	ShiftZone     string  `json:"shift_zone"`
	Note          string  `json:"note"`
}

const untilUsage = "when the override ends: an RFC 3339 time, or a duration from now such as 90m or 2h; omitted means no end"

const shiftUsage = "Write it as TZ=America/Los_Angeles Mon-Fri 09:00-13:00. A shift with no TZ= prefix is read in\n" +
	"  UTC, not in your zone or the server's. Setting a shift needs no re-vend and changes no credential."

// parseUntilFlag resolves --until: blank is no end; a duration counts from now; anything else is
// RFC 3339. The server checks that the result is in the future.
func parseUntilFlag(v string, now time.Time) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	if d, err := time.ParseDuration(v); err == nil {
		if d <= 0 {
			return "", fmt.Errorf("--until %q must be a duration over zero, an RFC 3339 time, or omitted for no end", v)
		}
		return now.Add(d).UTC().Format(time.RFC3339), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "", fmt.Errorf("--until %q is neither a duration such as 90m nor an RFC 3339 time such as %s", v, now.UTC().Format(time.RFC3339))
	}
	return t.UTC().Format(time.RFC3339), nil
}

// endpointRef is the one positional every presence verb takes, or a usage exit.
func endpointRef(c *cli, fs *flag.FlagSet, pos []string, verb string) (string, int) {
	switch {
	case len(pos) == 0:
		return "", c.usageError(fs, fmt.Sprintf("name the endpoint to %s (its slug, from `switchboard endpoint list`)", verb))
	case len(pos) > 1:
		return "", c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[1]))
	}
	return pos[0], exitOK
}

func presencePath(ref, tail string) string {
	return "/api/v1/endpoints/" + url.PathEscape(ref) + "/" + tail
}

// decodePresence decodes a route's answer, or fails on a malformed one.
func (c *cli) decodePresence(verb string, body []byte, out *presenceView) int {
	if err := json.Unmarshal(body, out); err != nil {
		return c.fail(fmt.Errorf("endpoint %s: malformed response: %w", verb, err))
	}
	return exitOK
}

// cmdEndpointClockIn is `endpoint clock-in REF [--until T]`: the human clocks the agent in.
func cmdEndpointClockIn(c *cli, args []string) int { return c.cmdEndpointClock(args, "in") }

// cmdEndpointClockOut is `endpoint clock-out REF [--until T]`: the human clocks the agent out.
func cmdEndpointClockOut(c *cli, args []string) int { return c.cmdEndpointClock(args, "out") }

// cmdEndpointClock is the body of clock-in and clock-out: same flags, same call, one word apart.
func (c *cli) cmdEndpointClock(args []string, p string) int {
	verb := "clock-" + p
	fs := c.flagSet("endpoint "+verb, "SLUG|ID",
		"Clock an endpoint you own "+p+" without touching its agent. An override set here has no cap and\n"+
			"  the agent's own clock_in or clock_out cannot end it: only you end it, by clearing it\n"+
			"  (switchboard endpoint presence REF --clear) or by setting presence again. With a shift it\n"+
			"  still ends at the shift's next boundary.")
	until := fs.String("until", "", untilUsage)
	clear := fs.Bool("clear", false, "clear the override instead of setting one: the shift or the default decides again")
	asJSON := fs.Bool("json", false, "print the raw API response")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	ref, exit := endpointRef(c, fs, pos, verb)
	if exit != exitOK {
		return exit
	}
	if *clear && strings.TrimSpace(*until) != "" {
		return c.usageError(fs, "--clear and --until cannot be combined: --clear removes the override")
	}
	return c.setPresence(fs, verb, ref, p, *until, *clear, *asJSON)
}

// setPresence is the call behind clock-in, clock-out and `presence --clear`.
func (c *cli) setPresence(fs *flag.FlagSet, verb, ref, p, until string, clear, asJSON bool) int {
	var body any
	if clear {
		body = nil
	} else {
		value, err := parseUntilFlag(until, c.now())
		if err != nil {
			return c.usageError(fs, err.Error())
		}
		in := map[string]any{"presence": p}
		if value != "" {
			in["until"] = value
		} else {
			in["until"] = nil
		}
		body = in
	}
	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	var raw []byte
	if clear {
		raw, err = api.del(presencePath(ref, "presence"))
	} else {
		raw, err = api.put(presencePath(ref, "presence"), body)
	}
	if err != nil {
		return c.fail(err)
	}
	if asJSON {
		return c.printJSON(raw)
	}
	var out presenceView
	if exit := c.decodePresence(verb, raw, &out); exit != exitOK {
		return exit
	}
	if clear {
		if out.Note != "" {
			fmt.Fprintf(c.stdout, "%s\n", out.Note)
		}
	} else {
		fmt.Fprintf(c.stdout, "Clocked %s %s: %s, set by you%s.\n", p, out.Slug, out.Presence, untilText(out.OverrideUntil))
		if out.Note != "" {
			fmt.Fprintf(c.stdout, "%s\n", out.Note)
		}
	}
	c.printPresence(out)
	return exitOK
}

// cmdEndpointPresence is `endpoint presence REF`: is it in or out, by what, until when.
func cmdEndpointPresence(c *cli, args []string) int {
	fs := c.flagSet("endpoint presence", "SLUG|ID",
		"Show whether an endpoint you own is in or out, what decided it (shift, agent, operator or\n"+
			"  default), when that next changes, its shift, and how many todos are waiting for a doorbell.\n"+
			"  --clear removes any override, whoever set it.")
	clear := fs.Bool("clear", false, "clear any override on the endpoint, the agent's included")
	asJSON := fs.Bool("json", false, "print the raw API response")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	ref, exit := endpointRef(c, fs, pos, "read")
	if exit != exitOK {
		return exit
	}
	if *clear {
		return c.setPresence(fs, "presence", ref, "", "", true, *asJSON)
	}
	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	raw, err := api.get(presencePath(ref, "presence"))
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		return c.printJSON(raw)
	}
	var out presenceView
	if exit := c.decodePresence("presence", raw, &out); exit != exitOK {
		return exit
	}
	c.printPresence(out)
	return exitOK
}

// printPresence renders one line of state, then the shift and the backlog.
func (c *cli) printPresence(out presenceView) {
	fmt.Fprintf(c.stdout, "%s is %s by %s%s; %d todo%s waiting for a doorbell.\n", out.Slug, out.Presence,
		out.Source, changeText(out.Until), out.Pending, plural(out.Pending))
	if out.Shift != nil && *out.Shift != "" {
		zone := out.ShiftZone
		if zone == "" {
			zone = "UTC"
		}
		fmt.Fprintf(c.stdout, "Shift: %s (read in %s)\n", *out.Shift, zone)
	}
}

// cmdEndpointShift is `endpoint shift REF [EXPR|--clear]`: set or clear the standing shift.
func cmdEndpointShift(c *cli, args []string) int {
	fs := c.flagSet("endpoint shift", "SLUG|ID [EXPR]",
		"Set the standing weekly shift of an endpoint you own, or clear it. While the shift puts the\n"+
			"  endpoint out it is not rung, and back in at the shift's start. No re-vend: the credential\n"+
			"  and the scope are unchanged.\n"+
			"  "+shiftUsage)
	clear := fs.Bool("clear", false, "clear the shift: the endpoint is in unless an override says otherwise")
	asJSON := fs.Bool("json", false, "print the raw API response")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	if len(pos) == 0 {
		return c.usageError(fs, "name the endpoint whose shift to set (its slug, from `switchboard endpoint list`)")
	}
	ref := pos[0]
	var shift *string
	switch {
	case len(pos) == 1 && !*clear:
		return c.usageError(fs, "give the shift expression, or --clear to remove it. "+oneLineShiftUsage)
	case len(pos) == 1:
	case len(pos) == 2 && !*clear:
		s := strings.Join(strings.Fields(pos[1]), " ")
		if s == "" {
			return c.usageError(fs, "the shift expression must not be empty. "+oneLineShiftUsage)
		}
		shift = &s
	case len(pos) > 2 || (len(pos) == 2 && *clear):
		return c.usageError(fs, "give either a shift expression or --clear, not both")
	}
	body := map[string]any{"shift": nil}
	if shift != nil {
		body["shift"] = *shift
	}
	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	raw, err := api.put(presencePath(ref, "shift"), body)
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		return c.printJSON(raw)
	}
	var out presenceView
	if exit := c.decodePresence("shift", raw, &out); exit != exitOK {
		return exit
	}
	if shift == nil {
		fmt.Fprintf(c.stdout, "Cleared the shift on %s.\n", out.Slug)
	} else {
		zone := out.ShiftZone
		if zone == "" {
			zone = "UTC"
		}
		fmt.Fprintf(c.stdout, "Set the shift on %s: %s (read in %s). No re-vend; its credential and scope are unchanged.\n",
			out.Slug, *shift, zone)
	}
	if out.Note != "" {
		fmt.Fprintf(c.stdout, "%s\n", out.Note)
	}
	c.printPresence(out)
	return exitOK
}

const oneLineShiftUsage = "Write it as TZ=America/Los_Angeles Mon-Fri 09:00-13:00: a shift with no TZ= prefix is read in UTC."

// untilText is ", until T" for a time-boxed override, and "" for one with no fixed end.
func untilText(t *string) string {
	if t == nil {
		return ""
	}
	return " until " + *t
}

// changeText is ", changing at T" when effective presence next changes, and "" when it never does.
func changeText(t *string) string {
	if t == nil {
		return ""
	}
	return ", changing at " + *t
}
