package openshell

import (
	"bytes"
	"strings"
	"testing"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/stretchr/testify/require"
)

func ocsf(msg string) v1.LogLine { return v1.LogLine{Level: "OCSF", Target: "ocsf", Message: msg} }

func TestParseDecision(t *testing.T) {
	tests := []struct {
		name string
		line v1.LogLine
		want Decision
		ok   bool
		// unparsed marks a decision line that must be counted as lost.
		unparsed bool
	}{
		{
			name: "allowed net", line: ocsf("NET:OPEN [INFO] ALLOWED /usr/lib/git-core/git-remote-http(0) -> github.com:443 [policy:durable-git engine:opa]"),
			want: Decision{Allowed: true, Kind: "NET", Activity: "OPEN", Binary: "/usr/lib/git-core/git-remote-http", Host: "github.com:443", Policy: "durable-git"}, ok: true,
		},
		{
			name: "denied net", line: ocsf("NET:OPEN [MED] DENIED /usr/local/bin/mise(0) -> api.github.com:443 [reason:transparent_tcp_policy_denied]"),
			want: Decision{Kind: "NET", Activity: "OPEN", Binary: "/usr/local/bin/mise", Host: "api.github.com:443", Reason: "transparent_tcp_policy_denied"}, ok: true,
		},
		{
			name: "allowed get", line: ocsf("HTTP:GET [INFO] ALLOWED GET https://github.com/o/r.git/info/refs [policy:durable-git engine:l7]"),
			want: Decision{Allowed: true, Kind: "HTTP", Method: "GET", Host: "github.com", Path: "/o/r.git/info/refs", Policy: "durable-git"}, ok: true,
		},
		{
			name: "allowed post", line: ocsf("HTTP:POST [INFO] ALLOWED POST https://github.com/o/r.git/git-receive-pack [policy:durable-git engine:l7]"),
			want: Decision{Allowed: true, Kind: "HTTP", Method: "POST", Host: "github.com", Path: "/o/r.git/git-receive-pack", Policy: "durable-git"}, ok: true,
		},
		{
			name: "denied get with reason", line: ocsf("HTTP:GET [MED] DENIED GET https://github.com/golang/go/info/refs [policy:durable-git engine:l7] [reason:L7_REQUEST deny GET github.com:443/golang/go/info/refs reason=GET /golang/go/info/refs not permitted by policy]"),
			want: Decision{Kind: "HTTP", Method: "GET", Host: "github.com", Path: "/golang/go/info/refs", Policy: "durable-git",
				Reason: "L7_REQUEST deny GET github.com:443/golang/go/info/refs reason=GET /golang/go/info/refs not permitted by policy"}, ok: true,
		},
		{
			name: "query is dropped", line: ocsf("HTTP:GET [INFO] ALLOWED GET https://release-assets.githubusercontent.com/a/b?sig=secret&se=1 [policy:mise engine:l7]"),
			want: Decision{Allowed: true, Kind: "HTTP", Method: "GET", Host: "release-assets.githubusercontent.com", Path: "/a/b", Policy: "mise"}, ok: true,
		},
		{
			name: "bypass refusal", line: ocsf("NET:REFUSE [MED] DENIED node(1234) -> 93.184.216.34:443/tcp [policy:bypass-detect engine:nftables] [reason:bypass]"),
			want: Decision{Kind: "NET", Activity: "REFUSE", Binary: "node", Host: "93.184.216.34:443", Policy: "bypass-detect", Reason: "bypass"}, ok: true,
		},
		{
			name: "DNS refusal without actor", line: ocsf("NET:REFUSE [MED] DENIED mise-versions.jdx.dev [reason:policy_dns_ineligible]"),
			want: Decision{Kind: "NET", Activity: "REFUSE", Host: "mise-versions.jdx.dev", Reason: "policy_dns_ineligible"}, ok: true,
		},
		{
			name: "allowed forward proxy with actor", line: ocsf("HTTP:GET [INFO] ALLOWED curl(88) -> GET http://example.com/path [policy:web engine:opa]"),
			want: Decision{Allowed: true, Kind: "HTTP", Binary: "curl", Method: "GET", Host: "example.com", Path: "/path", Policy: "web"}, ok: true,
		},
		{
			name: "denied forward proxy with actor", line: ocsf("HTTP:POST [MED] DENIED /usr/bin/curl(88) -> POST http://example.com/path [policy:- engine:opa] [reason:nope]"),
			want: Decision{Kind: "HTTP", Binary: "/usr/bin/curl", Method: "POST", Host: "example.com", Path: "/path", Reason: "nope"}, ok: true,
		},
		{
			name: "arrow after the url is not an actor separator", line: ocsf("HTTP:GET [INFO] ALLOWED GET http://example.com/a(1) -> b"),
			want: Decision{Allowed: true, Kind: "HTTP", Method: "GET", Host: "example.com", Path: "/a(1) -> b"}, ok: true,
		},
		{
			name: "net without a single policy", line: ocsf("NET:OPEN [INFO] ALLOWED /bin/curl(1) -> a.com:443 [policy:- engine:opa]"),
			want: Decision{Allowed: true, Kind: "NET", Activity: "OPEN", Binary: "/bin/curl", Host: "a.com:443"}, ok: true,
		},
		{
			name: "forward proxy rejection", line: ocsf("NET:FAIL [MED] DENIED example.com:80 [reason:x]"),
			want: Decision{Kind: "NET", Activity: "FAIL", Host: "example.com:80", Reason: "x"}, ok: true,
		},
		{
			name: "websocket message denied", line: ocsf("NET:OTHER [MED] DENIED example.com:443 [policy:web engine:l7-websocket]"),
			want: Decision{Kind: "NET", Activity: "OTHER", Host: "example.com:443", Policy: "web"}, ok: true,
		},
		{
			name: "credential traffic denied", line: ocsf("NET:TRAFFIC [MED] DENIED example.com:443 [policy:web engine:l7-websocket] [reason:y]"),
			want: Decision{Kind: "NET", Activity: "TRAFFIC", Host: "example.com:443", Policy: "web", Reason: "y"}, ok: true,
		},
		{name: "credential rewrite notice", line: ocsf("NET:OTHER [INFO] ALLOWED example.com:443 [policy:web engine:l7]")},
		{name: "failure without a verdict", line: ocsf("NET:FAIL [LOW] example.com:443")},
		{name: "denial without destination under another activity", line: ocsf("NET:FAIL [MED] DENIED [reason:x]"), unparsed: true},
		{name: "net head only", line: ocsf("NET:OPEN"), unparsed: true},
		{name: "net without severity", line: ocsf("NET:OPEN ALLOWED /bin/x(0) -> a.com:443"), unparsed: true},
		{name: "net arrow without destination", line: ocsf("NET:OPEN [INFO] ALLOWED /bin/x(0) -> /tcp"), unparsed: true},
		{name: "net unknown body", line: ocsf("NET:REFUSE [MED] DENIED something went wrong"), unparsed: true},
		{name: "http without url", line: ocsf("HTTP:GET [MED] DENIED GET [policy:p]"), unparsed: true},
		{name: "http without body", line: ocsf("HTTP:GET [MED] DENIED [policy:p]"), unparsed: true},
		{name: "http bad url", line: ocsf("HTTP:GET [INFO] ALLOWED curl(88) -> GET http://%zz/"), unparsed: true},
		{name: "http url without host", line: ocsf("HTTP:GET [INFO] ALLOWED GET nonsense"), unparsed: true},
		{name: "http url with a port but no host", line: ocsf("HTTP:GET [MED] DENIED curl(88) -> GET http://:8080/x [policy:p]"), unparsed: true},
		{name: "http actor without method", line: ocsf("HTTP:GET [INFO] ALLOWED curl(88) -> http://example.com/"), unparsed: true},
		{name: "other net op", line: ocsf("NET:LISTEN [INFO] ALLOWED 0.0.0.0:80")},
		{name: "other class", line: ocsf("PROC:LAUNCH [INFO] curl(88)")},
		{name: "actor only", line: ocsf("NET:REFUSE [MED] DENIED node(1234) [reason:x]"), unparsed: true},
		{name: "refuse without destination", line: ocsf("NET:REFUSE [MED] DENIED [reason:x]"), unparsed: true},
		{name: "config line", line: ocsf("CONFIG:LOADED [INFO] Acknowledged initial policy revision as loaded [version:2] [hash:abc]")},
		{name: "not ocsf", line: v1.LogLine{Target: "other", Message: "NET:OPEN [INFO] ALLOWED /bin/x(0) -> a.com:443"}},
		{name: "empty message", line: ocsf("")},
		{name: "no verdict", line: ocsf("NET:OPEN [INFO] LISTENING /bin/x(0) -> a.com:443")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, unparsed := parseDecision(tc.line)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.unparsed, unparsed)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestFormatDecisionsGroupsAndSorts(t *testing.T) {
	ds := []Decision{
		{Allowed: true, Kind: "HTTP", Method: "GET", Host: "b.com", Path: "/v1.2.3/x", Policy: "p"},
		{Allowed: true, Kind: "HTTP", Method: "GET", Host: "b.com", Path: "/v2.0.0/x", Policy: "p"},
		{Kind: "NET", Activity: "OPEN", Binary: "/bin/curl", Host: "a.com:443"},
		{Kind: "NET", Activity: "REFUSE", Host: "a.com"},
	}
	var buf bytes.Buffer
	require.NoError(t, FormatDecisions(&buf, ds))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 4)
	require.Equal(t, []string{"denied", "NET:REFUSE", "-", "-", "a.com", "-", "-", "1"}, strings.Fields(lines[1]))
	require.Equal(t, []string{"denied", "NET", "/bin/curl", "-", "a.com:443", "-", "-", "1"}, strings.Fields(lines[2]))
	require.Equal(t, []string{"allowed", "HTTP", "-", "GET", "b.com", "/*/x", "p", "2"}, strings.Fields(lines[3]))
}

func TestFormatDecisionsShowsTheActivityOfOtherDenials(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, FormatDecisions(&buf, []Decision{{Kind: "NET", Activity: "FAIL", Host: "a.com:80"}}))
	require.Contains(t, buf.String(), "NET:FAIL")
}

func TestFormatDecisionsShowsHTTPBinary(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, FormatDecisions(&buf, []Decision{{Allowed: true, Kind: "HTTP", Binary: "curl", Method: "GET", Host: "b.com", Path: "/x", Policy: "p"}}))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2)
	require.Equal(t, []string{"allowed", "HTTP", "curl", "GET", "b.com", "/x", "p", "1"}, strings.Fields(lines[1]))
}

func TestDecisionPatternGroupsVersionsAndHashes(t *testing.T) {
	tests := map[string]string{
		"/jqlang/jq/releases/download/jq-1.8.2/jq-linux-arm64":                                                       "/jqlang/jq/releases/download/*/jq-linux-arm64",
		"/api/github/repos/o/r/attestations/sha256:8b85c817833814ddca00a144c33705546355afccf0cf39b188f3cdb48b852309": "/api/github/repos/o/r/attestations/*",
		"/github-production-release-asset/123/bc90b8cc-1830-497a-99b0-4cd67ac89460":                                  "/github-production-release-asset/*/*",
		"/go/go1.27.4.linux-arm64.tar.gz":                                                                            "/go/*",
		"/data/jq.toml":                                                                                              "/data/jq.toml",
		"/v2/left-pad":                                                                                               "/*/left-pad",
		"":                                                                                                           "",
	}
	for in, want := range tests {
		require.Equal(t, want, Decision{Path: in}.Pattern(), in)
	}
}
