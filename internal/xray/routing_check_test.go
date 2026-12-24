package xray

import (
	"strings"
	"testing"
)

// The router builds its conditions inside the running core: a rule it refuses fails the whole
// config, and a bad attrs pattern panics there and drops every connection.
func TestPrepareApplyRoutingConfigRefusesWhatTheCoreRefuses(t *testing.T) {
	const valid = `{"type":"field","domain":["example.com"],"outboundTag":"direct"}`
	for name, tc := range map[string]struct{ rules, want string }{
		"attrs pattern":     {valid + `,{"ruleTag":"ads","attrs":{":path":"*"},"outboundTag":"direct"}`, `routing rule #2 (ads): attrs ":path": error parsing regexp`},
		"domain pattern":    {`{"comment":"my rule","domain":["regexp:*"],"outboundTag":"direct"}`, "routing rule #1 (my rule): domain: error parsing regexp"},
		"no matcher":        {`{"type":"field","outboundTag":"direct"}`, "routing rule #1: it matches nothing"},
		"empty lists":       {`{"domain":[],"user":[],"attrs":{},"outboundTag":"direct"}`, "routing rule #1: it matches nothing"},
		"webhook alone":     {`{"webhook":{"url":"https://a.example"},"outboundTag":"direct"}`, "routing rule #1: it matches nothing"},
		"no target":         {`{"domain":["example.com"]}`, "routing rule #1: it has no outboundTag or balancerTag"},
		"port":              {`{"port":"abc","outboundTag":"direct"}`, "routing rule #1: port: "},
		"local port range":  {`{"localPort":"90-","outboundTag":"direct"}`, "routing rule #1: localPort: "},
		"ip":                {`{"ip":["example.com"],"outboundTag":"direct"}`, "routing rule #1: ip: "},
		"local ip":          {`{"localIP":["10.0.0.0/33"],"outboundTag":"direct"}`, "routing rule #1: localIP: "},
		"geo token":         {`{"ip":["geoip:"],"outboundTag":"direct"}`, `routing rule #1: ip "geoip:": `},
		"duplicate ruleTag": {`{"ruleTag":"a","port":53,"outboundTag":"direct"},{"ruleTag":"a","port":54,"outboundTag":"direct"}`, `routing rule #2 (a): ruleTag "a" is already used by rule #1`},
		"wrong type":        {`{"domain":{"a":1},"outboundTag":"direct"}`, "routing rule #1: "},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := PrepareApplyRoutingConfig([]byte(`{"rules":[` + tc.rules + `]}`))
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to start with %q", err, tc.want)
			}
		})
	}
}

// A save must not fail because a geo file is not downloaded yet, an env: port has no value in the
// panel's own environment, or a rule or a list the core never builds is broken.
func TestValidateRoutingLeavesToTheCoreWhatOnlyItKnows(t *testing.T) {
	t.Chdir(t.TempDir())
	for name, routing := range map[string]string{
		"absent":         ``,
		"null":           `null`,
		"missing file":   `{"rules":[{"ip":["!geoip:ir","ext:nowhere.dat:x"],"domain":["geosite:cn@ads","ext-site:nowhere.dat:y"],"outboundTag":"direct"}]}`,
		"env port":       `{"rules":[{"port":"env:MY_PORT","outboundTag":"direct"}]}`,
		"disabled":       `{"rules":[{"enabled":false,"attrs":{"a":"*"}}]}`,
		"replaced list":  `{"rules":[{"domain":["regexp:*"],"domains":["example.com"],"outboundTag":"direct"}]}`,
		"comma strings":  `{"rules":[{"inboundTag":"a,b","network":["tcp","udp"],"protocol":"tls","balancerTag":"b"}]}`,
		"only localOS":   `{"rules":[{"localOS":["linux"],"outboundTag":"direct"}]}`,
		"only process":   `{"rules":[{"process":["self/"],"outboundTag":"direct"}]}`,
		"only user":      `{"rules":[{"user":["regexp:*"],"outboundTag":"direct"}]}`,
		"other key case": `{"rules":[{"localip":["127.0.0.1"],"OutboundTag":"direct"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateRouting([]byte(routing)); err != nil {
				t.Fatalf("ValidateRouting: %v", err)
			}
		})
	}
}
