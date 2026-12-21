package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// dryRun shows the exact request a tool would send for the given arguments,
// without sending it. Static and file secrets are never read into the output:
// they appear as {{ secrets.NAME }}, as do secrets the MCP client supplies in a
// header.
func dryRun(w io.Writer, rt *Runtime, toolName string, rawArgs string) error {
	t, ok := rt.Tools[toolName]
	if !ok {
		names := make([]string, 0, len(rt.Tools))
		for n := range rt.Tools {
			names = append(names, n)
		}
		sort.Strings(names)
		return fmt.Errorf("no tool named %q (tools: %s)", toolName, strings.Join(names, ", "))
	}
	args := map[string]any{}
	if strings.TrimSpace(rawArgs) != "" {
		if err := decodeJSON([]byte(rawArgs), &args); err != nil {
			return fmt.Errorf("--args must be a JSON object: %w", err)
		}
	}
	params, err := t.Cfg.validateArgs(args)
	if err != nil {
		return fmt.Errorf("arguments rejected: %w", err)
	}

	// Stand-in values that survive URL escaping, swapped back to the
	// {{ secrets.NAME }} form for display.
	vals := &Values{Params: params, Secrets: map[string]string{}}
	swaps := make([]string, 0, 2*len(rt.Cfg.Secrets))
	for name := range rt.Cfg.Secrets {
		marker := "SECRETMARKER" + name + "ENDMARKER"
		vals.Secrets[name] = marker
		swaps = append(swaps, marker, "{{ secrets."+name+" }}")
	}
	show := strings.NewReplacer(swaps...).Replace

	req, err := t.buildRequest(context.Background(), vals)
	if err != nil {
		return err
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}

	fmt.Fprintf(w, "dry run of tool %s (nothing was sent)\n", toolName)
	fmt.Fprintf(w, "  %s %s\n", req.Method, show(req.URL.String()))
	keys := make([]string, 0, len(req.Header))
	for k := range req.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "  %s: %s\n", k, show(req.Header.Get(k)))
	}
	if len(body) > 0 {
		var pretty bytes.Buffer
		if json.Indent(&pretty, body, "  ", "  ") == nil {
			body = pretty.Bytes()
		}
		fmt.Fprintf(w, "  body: %s\n", show(string(body)))
	}
	if len(params) > 0 {
		pk := make([]string, 0, len(params))
		for k := range params {
			pk = append(pk, k)
		}
		sort.Strings(pk)
		fmt.Fprintln(w, "  params after defaults:")
		for _, k := range pk {
			fmt.Fprintf(w, "    %s = %v\n", k, params[k])
		}
	}
	fmt.Fprintf(w, "  timeout %s, up to %d retries, response cut at %d bytes\n", t.timeout, t.retries, t.maxBytes)
	if p := t.Cfg.Response.Pick; p != "" {
		fmt.Fprintf(w, "  response: only %q is returned to the agent\n", p)
	}
	if t.cache != nil {
		fmt.Fprintln(w, "  response caching: on")
	}
	return nil
}
