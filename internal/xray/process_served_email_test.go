package xray

import (
	"encoding/json"
	"runtime"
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
	// Ten inbounds sharing 5,400 emails represent 54,000 initial memberships.
	const rosterSize = 5_400
	type clientEmail struct {
		Email string `json:"email"`
	}
	clients := make([]clientEmail, rosterSize)
	for i := range clients {
		clients[i].Email = "initial-" + strconv.Itoa(i) + "@example.test"
	}
	settings, err := json.Marshal(map[string][]clientEmail{"clients": clients})
	if err != nil {
		b.Fatal(err)
	}
	initial := &Config{InboundConfigs: make([]InboundConfig, 10)}
	for i := range initial.InboundConfigs {
		initial.InboundConfigs[i] = InboundConfig{Tag: strconv.Itoa(i), Settings: settings}
	}
	churn := func(p *Process) {
		for i := range maxAdditionalServedEmails {
			p.RecordServedEmail("churn-" + strconv.Itoa(i) + "@example.test")
		}
	}
	heapBytes := func() int64 {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}
	// Warm process-wide caches before taking heap deltas. These are
	// process-wide GC measurements, so small signed deltas can include noise.
	runtime.KeepAlive(newProcess(initial))
	baseline := heapBytes()
	p := &Process{process: newProcess(initial)}
	rosterHeap := heapBytes()
	churn(p)
	cappedHeap := heapBytes()
	p.RecordServedEmail("overflow")
	overflowHeap := heapBytes()
	runtime.KeepAlive(p)

	b.ReportAllocs()
	for b.Loop() {
		p := &Process{process: newProcess(initial)}
		churn(p)
		p.RecordServedEmail("overflow")
	}
	b.ReportMetric(float64(rosterSize+maxAdditionalServedEmails), "peak_emails")
	b.ReportMetric(float64(rosterHeap-baseline), "roster_heap_delta_B")
	b.ReportMetric(float64(cappedHeap-baseline), "capped_heap_delta_B")
	b.ReportMetric(float64(overflowHeap-baseline), "overflow_heap_delta_B")
}
