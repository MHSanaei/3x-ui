package xray

import (
	"strconv"
	"testing"
)

func TestServedEmailHistoryBoundsAndCoverage(t *testing.T) {
	inbound := InboundConfig{Tag: "existing", Settings: []byte(`{"clients":[{"email":"initial"}]}`)}
	initial := &Config{InboundConfigs: []InboundConfig{inbound}}
	p := &Process{process: newProcess(initial)}
	p.SetConfig(&Config{})
	inbound.Settings = []byte(`{"clients":[{"email":"hot-applied"}]}`)
	p.PutInbound(&inbound)
	p.DropInbound(inbound.Tag)
	p.RecordServedEmail("dynamic")

	for _, email := range []string{"initial", "hot-applied", "dynamic"} {
		if !p.HasServedInactiveEmail(nil, []string{email}) {
			t.Errorf("lost coverage for %q after hot removal", email)
		}
	}
	if p.HasServedInactiveEmail(nil, []string{"never-served"}) {
		t.Fatal("exact history reported an unserved candidate")
	}

	for i := range p.servedEmailLimit - len(p.servedEmails) {
		p.RecordServedEmail(strconv.Itoa(i))
	}
	p.RecordServedEmail("dynamic")
	if p.servedEmailsIncomplete || len(p.servedEmails) != 1+maxAdditionalServedEmails {
		t.Fatal("history overflowed before a new email crossed the limit")
	}
	p.RecordServedEmail("overflow")
	p.SetConfig(initial)
	p.PutInbound(&inbound)
	if !p.servedEmailsIncomplete || len(p.servedEmails) != 0 {
		t.Fatal("history stayed allocated or grew after overflow")
	}
	if !p.HasServedInactiveEmail(nil, nil) || !p.HasServedInactiveEmail(nil, []string{"initial", "overflow"}) {
		t.Fatal("bounded history lost the conservative session cutoff")
	}
	if p.HasServedInactiveEmail(map[string]struct{}{"initial": {}}, []string{"initial"}) {
		t.Fatal("bounded history flagged a client still in the desired config")
	}
	replacement := &Process{process: newProcess(initial)}
	if replacement.HasServedInactiveEmail(ClientEmails(initial), nil) {
		t.Fatal("new core reported uncovered sessions for its current roster")
	}
}

func BenchmarkServedEmailHistoryChurn(b *testing.B) {
	const churn = 200_000
	peak := 0
	for b.Loop() {
		p := &Process{process: newProcess(nil)}
		for i := range churn {
			p.RecordServedEmail(strconv.Itoa(i))
			peak = max(peak, len(p.servedEmails))
		}
	}
	b.ReportMetric(float64(peak), "peak_emails")
}
