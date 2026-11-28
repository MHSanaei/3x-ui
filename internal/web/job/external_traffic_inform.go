package job

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	externalInformTimeout   = 3 * time.Second
	maxInformAttempts       = 4
	maxInformClients        = 50_000
	maxInformTrafficSources = 10_000
	maxInformKeyLength      = 1024
)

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
	clients  map[string]xray.ClientTraffic
	traffic  map[informTrafficKey]xray.Traffic
	overflow bool
}

func (b *trafficInformBatch) markOverflow() {
	if !b.overflow {
		logger.Warning("ExternalTrafficInform buffer limit reached, some deltas were skipped")
		b.overflow = true
	}
}

type trafficInformDelivery struct {
	id       string
	batch    *trafficInformBatch
	body     []byte
	attempts int
}

type externalTrafficInform struct {
	mu             sync.Mutex
	sendMu         sync.Mutex
	cfg            service.ExternalTrafficInformConfig
	next           time.Time
	backoff        time.Duration
	pending        *trafficInformBatch
	inFlight       *trafficInformDelivery
	configWarned   bool
	settingService service.SettingService
}

func (j *externalTrafficInform) applyConfig(cfg service.ExternalTrafficInformConfig, now time.Time) {
	if j.cfg.URI != cfg.URI {
		j.pending = nil
		j.inFlight = nil
		j.backoff = 0
	}
	if j.cfg != cfg {
		j.next = now.Add(cfg.Interval)
	}
	j.cfg = cfg
}

func (j *externalTrafficInform) readConfig(ctx context.Context) (service.ExternalTrafficInformConfig, bool) {
	cfg, err := j.settingService.GetExternalTrafficInformConfig(ctx)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		if !j.configWarned {
			logger.Warning("ExternalTrafficInform settings are unavailable or invalid, skipping notification")
			j.configWarned = true
		}
		return cfg, false
	}
	j.configWarned = false
	return cfg, err == nil
}

func (j *externalTrafficInform) enqueue(ctx context.Context, traffics []*xray.Traffic, clients []*xray.ClientTraffic) {
	if len(traffics) == 0 && len(clients) == 0 {
		return
	}
	j.mu.Lock()
	observed := j.cfg
	j.mu.Unlock()
	cfg, ok := j.readConfig(ctx)
	if !ok {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.cfg != observed && j.cfg != cfg {
		return
	}
	j.applyConfig(cfg, time.Now())
	if cfg.URI == "" {
		return
	}
	if j.pending == nil {
		j.pending = &trafficInformBatch{clients: make(map[string]xray.ClientTraffic), traffic: make(map[informTrafficKey]xray.Traffic)}
	}
	batch := j.pending
	for _, row := range clients {
		if row == nil {
			continue
		}
		previous, exists := batch.clients[row.Email]
		if !exists && (len(batch.clients) >= maxInformClients || len(row.Email) > maxInformKeyLength) {
			batch.markOverflow()
			continue
		}
		batch.clients[row.Email] = xray.ClientTraffic{Email: row.Email, Up: previous.Up + row.Up, Down: previous.Down + row.Down}
	}
	for _, row := range traffics {
		if row == nil {
			continue
		}
		key := informTrafficKey{row.IsInbound, row.IsOutbound, row.Tag}
		previous, exists := batch.traffic[key]
		if !exists && (len(batch.traffic) >= maxInformTrafficSources || len(row.Tag) > maxInformKeyLength) {
			batch.markOverflow()
			continue
		}
		batch.traffic[key] = xray.Traffic{IsInbound: row.IsInbound, IsOutbound: row.IsOutbound, Tag: row.Tag, Up: previous.Up + row.Up, Down: previous.Down + row.Down}
	}
}

func (j *externalTrafficInform) due(now time.Time) bool {
	return (j.pending != nil || j.inFlight != nil) && !now.Before(j.next)
}

func (j *externalTrafficInform) deliver(ctx context.Context, now time.Time) {
	if !j.sendMu.TryLock() {
		return
	}
	defer j.sendMu.Unlock()

	j.mu.Lock()
	due := j.due(now)
	observed := j.cfg
	j.mu.Unlock()
	if !due {
		return
	}
	cfg, ok := j.readConfig(ctx)
	if !ok {
		j.mu.Lock()
		if ctx.Err() == nil && j.cfg == observed {
			j.next = now.Add(max(j.cfg.Interval, time.Minute))
		}
		j.mu.Unlock()
		return
	}
	j.mu.Lock()
	if j.cfg != observed && j.cfg != cfg {
		j.mu.Unlock()
		return
	}
	j.applyConfig(cfg, now)
	if !j.due(now) || cfg.URI == "" {
		j.mu.Unlock()
		return
	}
	if j.inFlight == nil {
		j.inFlight = &trafficInformDelivery{id: uuid.NewString(), batch: j.pending}
		j.pending = nil
	}
	delivery := j.inFlight
	j.mu.Unlock()

	status := delivery.send(ctx, cfg.URI)
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.inFlight != delivery || ctx.Err() != nil {
		return
	}
	delivery.attempts++
	acknowledged := status >= 200 && status < 300
	retryable := status == 0 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests ||
		(status >= 500 && status < 600)
	if acknowledged || !retryable || delivery.attempts >= maxInformAttempts {
		j.inFlight = nil
		j.backoff = 0
		j.next = now.Add(j.cfg.Interval)
		if !acknowledged {
			logger.Warningf("ExternalTrafficInform batch dropped after %d attempts (HTTP status %d; 0 means no response)", delivery.attempts, status)
		}
		return
	}
	j.backoff = min(max(j.cfg.Interval, 2*j.backoff), max(j.cfg.Interval, 5*time.Minute))
	j.next = now.Add(j.backoff)
	logger.Warning("ExternalTrafficInform delivery failed, retaining the batch for retry")
}

func (d *trafficInformDelivery) send(ctx context.Context, uri string) int {
	if d.body == nil {
		d.body, _ = json.Marshal(struct {
			Clients []xray.ClientTraffic `json:"clientTraffics"`
			Traffic []xray.Traffic       `json:"inboundTraffics"`
		}{slices.Collect(maps.Values(d.batch.clients)), slices.Collect(maps.Values(d.batch.traffic))})
		d.batch = nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uri, bytes.NewReader(d.body))
	if err != nil {
		return 0
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("Idempotency-Key", d.id)
	resp, err := externalInformClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode
}
