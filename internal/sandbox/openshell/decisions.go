package openshell

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
)

// decisionLogLines is a ceiling, because the gateway's own log buffer is smaller.
const decisionLogLines = 5000

// Decision is one network request the sandbox proxy allowed or denied.
type Decision struct {
	Time     time.Time
	Allowed  bool
	Kind     string // "NET" or "HTTP"
	Activity string // the OCSF activity for NET, such as "OPEN", "REFUSE" or "FAIL"; empty for HTTP
	Binary   string // without the "(pid)" suffix; empty when no process is known
	Method   string // HTTP only
	Host     string // host:port for NET (no port for DNS refusals), host for HTTP
	Path     string // HTTP only, no query
	Policy   string // empty when none
	Reason   string
}

// parseDecision reads one sandbox log line. unparsed marks a NET or HTTP decision line that couldn't be read, as opposed to a line that isn't one.
func parseDecision(line v1.LogLine) (d Decision, ok, unparsed bool) {
	if line.Target != "ocsf" {
		return Decision{}, false, false
	}
	head, rest, _ := strings.Cut(line.Message, " ")
	kind, op, ok := strings.Cut(head, ":")
	if !ok || kind != "NET" && kind != "HTTP" {
		return Decision{}, false, false
	}
	// Skip the "[INFO]" severity.
	_, rest, ok = strings.Cut(rest, "] ")
	if !ok {
		return Decision{}, false, true
	}
	verdict, rest, _ := strings.Cut(rest, " ")
	if verdict != "ALLOWED" && verdict != "DENIED" {
		return Decision{}, false, false
	}
	// Other activities log real denials, but their ALLOWED lines are notices about a request already logged, such as a credential rewrite.
	if kind == "NET" && verdict == "ALLOWED" && op != "OPEN" && op != "REFUSE" {
		return Decision{}, false, false
	}
	// No token in the body holds a space, so the first " [" starts the attributes; the body is empty when they follow the verdict directly.
	body, attrs, _ := strings.Cut(" "+rest, " [")
	body = strings.TrimPrefix(body, " ")
	d = Decision{Time: line.Timestamp, Allowed: verdict == "ALLOWED", Kind: kind}
	if kind == "NET" {
		d.Activity = op
		if d.Binary, d.Host, ok = parseNetBody(body); !ok {
			return Decision{}, false, true
		}
	} else if d.Binary, d.Method, d.Host, d.Path, ok = parseHTTPBody(op, body); !ok {
		return Decision{}, false, true
	}
	if _, v, ok := strings.Cut(attrs, "policy:"); ok {
		// "-" means no single policy decided.
		if p := v[:strings.IndexAny(v+" ", " ]")]; p != "-" {
			d.Policy = p
		}
	}
	if _, v, ok := strings.Cut(attrs, "reason:"); ok {
		d.Reason = strings.TrimSuffix(v, "]")
	}
	return d, true, false
}

// parseNetBody splits "actor(pid) -> dst/proto", where the actor may be absent.
func parseNetBody(body string) (bin, host string, ok bool) {
	bin, host, ok = strings.Cut(body, " -> ")
	if !ok {
		// With no arrow the body is either the destination or the actor, which ends in "(pid)".
		if strings.HasSuffix(body, ")") {
			return "", "", false
		}
		bin, host = "", body
	}
	// Bypass detection appends "/proto" to the destination.
	if i := strings.LastIndex(host, "/"); i >= 0 {
		host = host[:i]
	}
	return trimPID(bin), host, host != "" && !strings.Contains(host, " ")
}

// parseHTTPBody splits "actor(pid) -> METHOD url", where the actor may be absent.
func parseHTTPBody(op, body string) (bin, method, host, path string, ok bool) {
	// Only an arrow between an actor and the method separates them.
	if actor, req, found := strings.Cut(body, " -> "); found && strings.HasSuffix(actor, ")") && strings.HasPrefix(req, op+" ") {
		bin, body = trimPID(actor), req
	}
	method, raw, ok := strings.Cut(body, " ")
	if !ok {
		return "", "", "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", "", "", "", false
	}
	return bin, method, u.Hostname(), u.Path, true
}

func trimPID(actor string) string {
	name, _, _ := strings.CutLast(actor, "(")
	return name
}

// Decisions returns the network decisions the sandbox logged since the given time, and how many decision lines couldn't be parsed.
func (l *Launcher) Decisions(ctx context.Context, name string, since time.Time) ([]Decision, int, error) {
	res, err := l.c.Sandboxes().GetLogs(ctx, l.ws, name, v1.WithLogSources("sandbox"), v1.WithLogLines(decisionLogLines), v1.WithLogSince(since))
	if err != nil {
		return nil, 0, fmt.Errorf("failed to read sandbox logs: %w", err)
	}
	var ds []Decision
	var unparsed int
	for _, line := range res.Lines {
		d, ok, bad := parseDecision(line)
		if ok {
			ds = append(ds, d)
		}
		if bad {
			unparsed++
		}
	}
	return ds, unparsed, nil
}

// Pattern is the path with versioned, numeric and hash-like segments shown as "*", so repeated requests group.
func (d Decision) Pattern() string {
	if d.Path == "" {
		return ""
	}
	segs := strings.Split(d.Path, "/")
	for i, s := range segs {
		if versionLike(s) {
			segs[i] = "*"
		}
	}
	return strings.Join(segs, "/")
}

func versionLike(s string) bool {
	if len(s) >= 32 || versionRE.MatchString(s) {
		return true
	}
	s = strings.TrimPrefix(s, "v")
	return s != "" && s[0] >= '0' && s[0] <= '9'
}

var versionRE = regexp.MustCompile(`\d+\.\d+`)

// FormatDecisions writes one row per distinct request shape, with how often it happened.
func FormatDecisions(w io.Writer, ds []Decision) error {
	type key struct {
		allowed                                            bool
		kind, activity, binary, method, host, path, policy string
	}
	counts := map[key]int{}
	for _, d := range ds {
		counts[key{d.Allowed, d.Kind, d.Activity, d.Binary, d.Method, d.Host, d.Pattern(), d.Policy}]++
	}
	keys := make([]key, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int {
		return cmp.Or(cmp.Compare(a.host, b.host), cmp.Compare(a.path, b.path), cmp.Compare(a.binary, b.binary),
			cmp.Compare(a.method, b.method), cmp.Compare(a.policy, b.policy), cmp.Compare(a.kind, b.kind), cmp.Compare(a.activity, b.activity), cmpBool(a.allowed, b.allowed))
	})
	dash := func(s string) string { return cmp.Or(s, "-") }
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DECISION\tKIND\tBINARY\tMETHOD\tHOST\tPATH\tPOLICY\tCOUNT")
	for _, k := range keys {
		verdict := "denied"
		if k.allowed {
			verdict = "allowed"
		}
		kind := k.kind
		if k.activity != "" && k.activity != "OPEN" {
			kind += ":" + k.activity
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n", verdict, kind, dash(k.binary), dash(k.method), k.host, dash(k.path), dash(k.policy), counts[k])
	}
	return tw.Flush()
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	}
	return 1
}
