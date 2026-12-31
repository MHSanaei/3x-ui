package job

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const externalInformTimeout = 3 * time.Second

var externalInformClient = &http.Client{
	Timeout:       externalInformTimeout,
	Transport:     &http.Transport{DialContext: netsafe.SSRFGuardedDialContext, IdleConnTimeout: time.Minute, MaxIdleConnsPerHost: 1},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type informTrafficKey struct {
	inbound, outbound bool
	tag               string
}

type trafficInformBatch struct {
	clients map[string]xray.ClientTraffic
	traffic map[informTrafficKey]xray.Traffic
}

func (b *trafficInformBatch) add(traffics []*xray.Traffic, clients []*xray.ClientTraffic) {
	for _, row := range clients {
		if row == nil {
			continue
		}
		sum := b.clients[row.Email]
		b.clients[row.Email] = xray.ClientTraffic{Email: row.Email, Up: sum.Up + row.Up, Down: sum.Down + row.Down}
	}
	for _, row := range traffics {
		if row == nil {
			continue
		}
		key := informTrafficKey{row.IsInbound, row.IsOutbound, row.Tag}
		sum := b.traffic[key]
		b.traffic[key] = xray.Traffic{IsInbound: row.IsInbound, IsOutbound: row.IsOutbound, Tag: row.Tag, Up: sum.Up + row.Up, Down: sum.Down + row.Down}
	}
}

func (b *trafficInformBatch) body() ([]byte, error) {
	clients := slices.SortedFunc(maps.Values(b.clients), func(x, y xray.ClientTraffic) int { return cmp.Compare(x.Email, y.Email) })
	traffic := slices.SortedFunc(maps.Values(b.traffic), func(x, y xray.Traffic) int {
		return cmp.Or(cmp.Compare(x.Tag, y.Tag), cmp.Compare(fmt.Sprint(x.IsInbound, x.IsOutbound), fmt.Sprint(y.IsInbound, y.IsOutbound)))
	})
	return json.Marshal(struct {
		Clients []xray.ClientTraffic `json:"clientTraffics"`
		Traffic []xray.Traffic       `json:"inboundTraffics"`
	}{slices.Clip(append([]xray.ClientTraffic{}, clients...)), slices.Clip(append([]xray.Traffic{}, traffic...))})
}

// externalTrafficInform sums deltas between sends and posts each batch exactly once:
// a receiver that does not deduplicate would count a repeated batch twice.
type externalTrafficInform struct {
	settingService service.SettingService

	mu       sync.Mutex
	pending  *trafficInformBatch
	nextSend time.Time
	problem  string
	lost     int
	sending  sync.WaitGroup
}

// collect adds one accounting poll's deltas and hands out the batch once its interval has passed.
// now is when the poll fired, not when its accounting finished.
func (j *externalTrafficInform) collect(now time.Time, traffics []*xray.Traffic, clients []*xray.ClientTraffic) (due *trafficInformBatch, uri string) {
	cfg, err := j.settingService.GetExternalTrafficInformConfig()
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case err != nil:
		j.noteProblem("settings", "Skipping external traffic notification: settings are unavailable: "+err.Error())
		return nil, ""
	case !cfg.Enabled:
		j.pending, j.nextSend, j.problem, j.lost = nil, time.Time{}, "", 0
		return nil, ""
	case cfg.SkipReason != "":
		j.noteProblem(cfg.SkipReason, "Skipping external traffic notification: "+cfg.SkipReason)
		return nil, ""
	}
	if len(traffics) > 0 || len(clients) > 0 {
		if j.pending == nil {
			j.pending = &trafficInformBatch{clients: make(map[string]xray.ClientTraffic), traffic: make(map[informTrafficKey]xray.Traffic)}
		}
		j.pending.add(traffics, clients)
	}
	if j.pending == nil || now.Before(j.nextSend) {
		return nil, ""
	}
	due, j.pending = j.pending, nil
	// Polls fire on whole seconds, each a few milliseconds late: without the truncation
	// the next poll lands just before nextSend and a 5s interval sends every 10s.
	j.nextSend = now.Truncate(time.Second).Add(cfg.Interval)
	return due, cfg.URI
}

// deliverAsync keeps a slow receiver off the accounting tick, where it would delay the next poll.
func (j *externalTrafficInform) deliverAsync(batch *trafficInformBatch, uri string) {
	j.sending.Add(1)
	common.GoRecover("external-traffic-inform", func() {
		defer j.sending.Done()
		j.deliver(batch, uri)
	})
}

// flush sends the batch still waiting for its interval and waits for every send, before the process exits.
func (j *externalTrafficInform) flush() {
	j.mu.Lock()
	batch := j.pending
	j.pending = nil
	j.mu.Unlock()
	if batch != nil {
		cfg, err := j.settingService.GetExternalTrafficInformConfig()
		if err == nil && cfg.Enabled && cfg.SkipReason == "" {
			j.deliverAsync(batch, cfg.URI)
		}
	}
	j.sending.Wait()
}

// deliver posts one batch once. A failure is reported and the batch is dropped, as it always was.
func (j *externalTrafficInform) deliver(batch *trafficInformBatch, uri string) {
	reason := postTrafficInform(batch, uri)
	j.mu.Lock()
	defer j.mu.Unlock()
	if reason != "" {
		j.noteProblem("delivery", "External traffic notification was not delivered: "+reason)
		return
	}
	if j.lost > 0 {
		logger.Infof("External traffic notifications resumed after %d undelivered batch(es)", j.lost)
	}
	j.problem, j.lost = "", 0
}

// noteProblem warns when a problem starts or changes, not on every batch it costs (#7261).
func (j *externalTrafficInform) noteProblem(problem, warning string) {
	j.lost++
	if j.problem != problem {
		j.problem = problem
		logger.Warning(warning)
	}
}

func postTrafficInform(batch *trafficInformBatch, uri string) (failure string) {
	body, err := batch.body()
	if err != nil {
		return err.Error()
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, uri, bytes.NewReader(body))
	if err != nil {
		return "the request could not be built"
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	resp, err := externalInformClient.Do(req)
	if err != nil {
		// url.Error repeats the full URI, which may carry a token in its query.
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			err = wrapped.Err
		}
		return err.Error()
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Sprintf("the receiver answered HTTP %d", resp.StatusCode)
	}
	return ""
}
