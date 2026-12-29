package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// A client of several servers is one client, so an edit of it on one node is taken over once every other server
// has the same. Until then this panel's version stays, and after a pause the node gets it back.
const (
	firstVersionPause = 30 * time.Second
	maxVersionPause   = 24 * time.Hour
)

// clientDispute is a client that a node has in another version than this panel.
type clientDispute struct {
	email string
	// there is its name on the node, and version stands for the values it has there. Either is empty when as here.
	there, version string
	// deadline marks the client's deadline as one of those values.
	deadline bool
	// next is when the node gets this panel's version back, zero while another server was not heard yet.
	next time.Time
}

// versionPause grows each time the same client has to be given back: another panel may insist on its version.
type versionPause struct {
	length time.Duration
	seen   time.Time
}

// nodeClientVersions is what the last reports of one node said about the clients it shares with other servers.
type nodeClientVersions struct {
	disputes map[int]clientDispute // by client record id
	unclear  map[int]struct{}
	pauses   map[int]versionPause
	judgeAt  time.Time
}

// sharedClientVersions is guarded by nodeSnapshotMergeMu. A restart forgets it, which costs one more pause.
var sharedClientVersions struct {
	generation uint64
	nodes      map[int]*nodeClientVersions
}

func clientVersionsOf(nodeID int) *nodeClientVersions {
	if generation := database.ConnectionGeneration(); sharedClientVersions.nodes == nil || sharedClientVersions.generation != generation {
		sharedClientVersions.generation, sharedClientVersions.nodes = generation, map[int]*nodeClientVersions{}
	}
	return sharedClientVersions.nodes[nodeID]
}

// clientVerdicts is what one merge does with the clients the node has in another version. It becomes the
// node's nodeClientVersions with the commit.
type clientVerdicts struct {
	nodeID  int
	now     time.Time
	before  *nodeClientVersions
	after   *nodeClientVersions
	answers map[int]consent
	// taken are shared clients whose version there becomes the one here, by email.
	taken map[string]struct{}
	// edited are the emails whose deadline somebody changed on the node and this panel takes over.
	edited map[string]struct{}
	// given get this panel's version back with the push this merge asks for; held stay as they are on both sides.
	given, held map[string]struct{}
	// renamed are the given ones that have another name there.
	renamed map[string]struct{}
	// renamedHere took their name from this report. What the node had before is stored under the old one.
	renamedHere map[string]struct{}
}

// recallClientVersions starts from the node's last report that could be judged.
func recallClientVersions(nodeID int, now time.Time) *clientVerdicts {
	v := &clientVerdicts{
		nodeID: nodeID, now: now, before: clientVersionsOf(nodeID),
		taken: map[string]struct{}{}, edited: map[string]struct{}{}, given: map[string]struct{}{}, held: map[string]struct{}{},
		renamed: map[string]struct{}{}, renamedHere: map[string]struct{}{}, answers: map[int]consent{},
	}
	if v.before == nil {
		v.before = &nodeClientVersions{}
	}
	return v
}

// mustJudge reports a dispute whose pause is over, so that an unchanged report has to be gone over too.
func (v *clientVerdicts) mustJudge() bool {
	return !v.before.judgeAt.IsZero() && !v.now.Before(v.before.judgeAt)
}

// begin makes room for a new judgement of every client in the report.
func (v *clientVerdicts) begin() {
	v.after = &nodeClientVersions{disputes: map[int]clientDispute{}, unclear: map[int]struct{}{}, pauses: map[int]versionPause{}}
	for id, pause := range v.before.pauses {
		if v.now.Sub(pause.seen) <= 4*pause.length {
			v.after.pauses[id] = pause
		}
	}
}

// judging tells a merge that goes over the clients from one that keeps to what the last one found.
func (v *clientVerdicts) judging() bool { return v.after != nil }

// commit is called once the merge is stored.
func (v *clientVerdicts) commit() {
	if v.after == nil {
		return
	}
	clientVersionsOf(v.nodeID)
	sharedClientVersions.nodes[v.nodeID] = v.after
}

// open notes a client that keeps this panel's version, and what its other servers say to the one on the node.
func (v *clientVerdicts) open(record *model.ClientRecord, found clientDispute, answer consent) {
	if known, both := v.after.disputes[record.Id]; both {
		found.there, answer = known.there, max(answer, v.answers[record.Id])
	}
	found.email = record.Email
	v.after.disputes[record.Id], v.answers[record.Id] = found, answer
	if _, waited := v.after.pauses[record.Id]; !waited {
		v.after.pauses[record.Id] = versionPause{length: firstPauseOf(v.now.Sub(time.UnixMilli(record.UpdatedAt)))}
	}
}

// firstPauseOf grows with the time since this panel last changed the client: where two panels each want their
// own version, the later change should be the one that is put back first.
func firstPauseOf(age time.Duration) time.Duration {
	steps := math.Log2(1 + max(age, 0).Seconds()/firstVersionPause.Seconds())
	return firstVersionPause + time.Duration(steps*float64(firstVersionPause)/2)
}

// settle says which of the open disputes are over: the node then gets this panel's version back.
func (v *clientVerdicts) settle() {
	judgeAgain := func(at time.Time) {
		if v.after.judgeAt.IsZero() || at.Before(v.after.judgeAt) {
			v.after.judgeAt = at
		}
	}
	for id, found := range v.after.disputes {
		if v.answers[id] == consentUnknown {
			v.held[found.email] = struct{}{}
			judgeAgain(v.now.Add(firstVersionPause / 2))
			continue
		}
		pause := v.after.pauses[id]
		pause.seen = v.now
		before := v.before.disputes[id]
		found.next = before.next
		if found.next.IsZero() || before.there != found.there || before.version != found.version {
			found.next = v.now.Add(pause.length + rand.N(pause.length/2))
		}
		if v.now.Before(found.next) {
			v.held[found.email] = struct{}{}
		} else {
			logger.Infof("node %d has client %.64q in another version than this panel, giving it this one", v.nodeID, found.email)
			v.given[found.email] = struct{}{}
			if found.there != "" {
				v.renamed[found.email] = struct{}{}
			}
			pause.length = min(2*pause.length, maxVersionPause)
			found.next = v.now.Add(pause.length + rand.N(pause.length/2))
		}
		v.after.pauses[id], v.after.disputes[id] = pause, found
		judgeAgain(found.next)
	}
}

// namesHere maps the names of clients on the node to those they keep here.
func (v *clientVerdicts) namesHere() map[string]string {
	last := v.after
	if last == nil {
		last = v.before
	}
	names := make(map[string]string)
	for _, d := range last.disputes {
		if d.there != "" {
			names[d.there] = d.email
		}
	}
	return names
}

// deadlinesHere are the clients whose deadline on the node is not taken, with the one they have here.
func (v *clientVerdicts) deadlinesHere(rows map[string]*xray.ClientTraffic) map[string]int64 {
	last := v.after
	if last == nil {
		last = v.before
	}
	deadlines := make(map[string]int64)
	for _, d := range last.disputes {
		if row := rows[d.email]; d.deadline && row != nil {
			deadlines[d.email] = row.ExpiryTime
		}
	}
	return deadlines
}

// mark stands for the clients the next push must leave out or name, in the source of an inbound's base.
func (v *clientVerdicts) mark() string {
	if len(v.held)+len(v.given) == 0 {
		return ""
	}
	raw, _ := json.Marshal([][]string{slices.Sorted(maps.Keys(v.held)), slices.Sorted(maps.Keys(v.given))})
	sum := sha256.Sum256(raw)
	return "+" + hex.EncodeToString(sum[:8])
}

// baseClients is what the next push of an inbound is compared with: the clients as the node listed them, but
// those that must wait as this panel has them, so that the push does not name them.
func (v *clientVerdicts) baseClients(listed, own []model.Client) []model.Client {
	if len(v.held)+len(v.renamed) == 0 {
		return listed
	}
	ownByEmail := make(map[string]*model.Client, len(v.held))
	for i := range own {
		if _, held := v.held[own[i].Email]; held {
			ownByEmail[own[i].Email] = &own[i]
		}
	}
	deadlines := make(map[string]struct{})
	for _, d := range v.after.disputes {
		if d.deadline {
			deadlines[d.email] = struct{}{}
		}
	}
	clients := make([]model.Client, 0, len(listed))
	for i := range listed {
		if _, unknownThere := v.renamed[listed[i].Email]; unknownThere {
			continue
		}
		if mine := ownByEmail[listed[i].Email]; mine != nil {
			// Being off, or not started, is this panel's to settle at once.
			client := *mine
			client.Enable = listed[i].Enable
			if _, disputed := deadlines[client.Email]; !disputed {
				client.ExpiryTime = listed[i].ExpiryTime
			}
			clients = append(clients, client)
			continue
		}
		clients = append(clients, listed[i])
	}
	return clients
}

// consent is what the other servers of a client say to the version one node has.
type consent int

const (
	consentGiven consent = iota
	// consentUnknown waits for a node that is away, has config to receive, or was not heard since this panel started.
	consentUnknown
	consentRefused
)

// sharedClientHosts are the servers a client runs on, other than one node.
type sharedClientHosts struct {
	local bool
	nodes []int
	away  bool
	// off are the nodes switched off here. They have no say, and are brought up to date when they are back.
	off []int
}

func loadSharedClientHosts(tx *gorm.DB, nodeID int, clientIDs []int) (map[int]sharedClientHosts, error) {
	hosts := make(map[int]sharedClientHosts, len(clientIDs))
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var rows []struct {
			ClientID    int
			NodeID      *int
			Enable      *bool
			Status      *string
			ConfigDirty *bool
		}
		if err := tx.Table("client_inbounds ci").
			Select("DISTINCT ci.client_id, i.node_id, n.enable, n.status, n.config_dirty").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Joins("LEFT JOIN nodes n ON n.id = i.node_id").
			Where("ci.client_id IN ? AND (i.node_id IS NULL OR i.node_id <> ?)", batch, nodeID).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			host := hosts[row.ClientID]
			switch {
			case row.NodeID == nil:
				host.local = true
			case row.Enable != nil && !*row.Enable:
				host.off = append(host.off, *row.NodeID)
			case row.Status == nil || *row.Status != "online" || row.ConfigDirty == nil || *row.ConfigDirty:
				host.away = true
			default:
				host.nodes = append(host.nodes, *row.NodeID)
			}
			hosts[row.ClientID] = host
		}
	}
	return hosts, nil
}

// consentTo asks for client id whether the other servers have it like the node, by what same says of their disputes.
func (hosts sharedClientHosts) consentTo(id int, same func(clientDispute) bool) consent {
	if hosts.local {
		return consentRefused
	}
	answer := consentGiven
	if hosts.away {
		answer = consentUnknown
	}
	for _, nodeID := range hosts.nodes {
		other := clientVersionsOf(nodeID)
		if other == nil {
			answer = consentUnknown
			continue
		}
		if _, unclear := other.unclear[id]; unclear {
			answer = consentUnknown
			continue
		}
		if !same(other.disputes[id]) {
			return consentRefused
		}
	}
	return answer
}

// clientReport is what the judgement needs of one report besides its inbounds.
type clientReport struct {
	snap    *runtime.TrafficSnapshot
	central map[string]*model.Inbound
	rows    map[string]*xray.ClientTraffic
	cache   *nodeSettingsCache
	// settled leaves out clients whose state there is about to change for a reason this panel knows.
	settled func(c *model.Inbound, email string) bool
	// renewed reports a deadline that a new period on the node moved.
	renewed func(row *xray.ClientTraffic, cs xray.ClientTraffic) bool
}

// judgeClientVersions decides about each client the node has in another version than this panel. One that runs
// only there follows the node; for these only the deadline needs a look, as it also moves without an edit.
func (v *clientVerdicts) judgeClientVersions(tx *gorm.DB, claims *nodeClientClaims, report *clientReport) error {
	type sighting struct {
		record   *model.ClientRecord
		versions map[string]struct{}
		deadline bool
	}
	sighted := make(map[int]*sighting)
	for _, snapIb := range report.snap.Inbounds {
		if snapIb == nil || report.central[snapIb.Tag] == nil {
			continue
		}
		c := report.central[snapIb.Tag]
		clients, err := report.cache.typed(snapIb.Settings)
		if err != nil {
			continue
		}
		stats := make(map[string]xray.ClientTraffic, len(snapIb.ClientStats))
		for _, cs := range snapIb.ClientStats {
			stats[cs.Email] = cs
		}
		// changedThere reports whether the node itself changed the client since this panel last knew what it has.
		baseLoaded := false
		changedThere := func(client *model.Client) (bool, error) {
			if _, renamed := v.renamedHere[client.Email]; renamed {
				return true, nil
			}
			if !baseLoaded {
				if err := loadInboundBasesTx(tx, []*model.Inbound{c}); err != nil {
					return false, err
				}
				baseLoaded = true
			}
			return runtime.ClientDiffersFromBase(c, *client), nil
		}
		for i := range clients {
			client := &clients[i]
			record, row := claims.shared[client.Email], report.rows[client.Email]
			if _, rejoined := claims.rejoined[client.Email]; rejoined {
				continue
			}
			if !report.settled(c, client.Email) {
				if record != nil {
					v.after.unclear[record.Id] = struct{}{}
				}
				continue
			}
			cs, counted := stats[client.Email]
			deadline := counted && row != nil && cs.ExpiryTime != row.ExpiryTime &&
				(row.ExpiryTime >= 0 || cs.ExpiryTime <= 0) && !report.renewed(row, cs)
			if deadline && (record == nil || row.ExpiryTime > 0 && !v.before.disputes[record.Id].deadline) {
				// Lagging behind this panel, or not started there yet, is no edit.
				if deadline, err = changedThere(client); err != nil {
					return err
				}
				deadline = deadline && client.ExpiryTime == cs.ExpiryTime
			}
			if record == nil {
				if _, refused := claims.refused[client.Email]; deadline && !refused {
					v.edited[client.Email] = struct{}{}
				}
				continue
			}
			seen := sighted[record.Id]
			if seen == nil {
				seen = &sighting{record: record, versions: map[string]struct{}{}}
				sighted[record.Id] = seen
			}
			version := sharedClientVersion(record, client)
			if deadline {
				version += "|" + strconv.FormatInt(cs.ExpiryTime, 10)
				seen.deadline = true
			}
			seen.versions[version] = struct{}{}
		}
	}
	differing := make([]int, 0, len(sighted))
	for id, seen := range sighted {
		if _, same := seen.versions[""]; !same || len(seen.versions) > 1 {
			differing = append(differing, id)
		}
	}
	if len(differing) == 0 {
		return nil
	}
	slices.Sort(differing)
	hosts, err := loadSharedClientHosts(tx, v.nodeID, differing)
	if err != nil {
		return err
	}
	for _, id := range differing {
		seen := sighted[id]
		version := strings.Join(slices.Sorted(maps.Keys(seen.versions)), "&")
		found := clientDispute{version: version, deadline: seen.deadline}
		answer := consentRefused
		if len(seen.versions) == 1 {
			answer = hosts[id].consentTo(id, func(there clientDispute) bool { return there.version == version })
		}
		if answer != consentGiven {
			v.open(seen.record, found, answer)
			continue
		}
		v.taken[seen.record.Email] = struct{}{}
		if found.deadline {
			v.edited[seen.record.Email] = struct{}{}
		}
		if _, renamed := v.after.disputes[id]; !renamed {
			delete(v.after.pauses, id)
		}
		logger.Infof("every server of client %.64q has it in another version than this panel, taking it over", seen.record.Email)
	}
	return nil
}

// sharedClientVersion stands for the values of a client that belong to all its inbounds, empty when as here.
func sharedClientVersion(record *model.ClientRecord, reported *model.Client) string {
	there := sharedValuesThere(record, reported)
	if there == nil {
		return ""
	}
	// Its name is judged apart, and what this panel keeps with the record can change between two reports.
	there.Id, there.Email, there.CreatedAt, there.UpdatedAt = 0, "", 0, 0
	there.Enable, there.ExpiryTime, there.Comment, there.Password = false, 0, "", ""
	raw, _ := json.Marshal(there)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// putNamesHere gives the clients of a report the names they have on this panel.
func putNamesHere(snap *runtime.TrafficSnapshot, names map[string]string) {
	if len(names) == 0 {
		return
	}
	rename := func(emails []string) []string {
		renamed := slices.Clone(emails)
		for i := range renamed {
			if here, other := names[renamed[i]]; other {
				renamed[i] = here
			}
		}
		return renamed
	}
	for _, ib := range snap.Inbounds {
		if ib == nil {
			continue
		}
		for i := range ib.ClientStats {
			if here, other := names[ib.ClientStats[i].Email]; other {
				ib.ClientStats[i].Email = here
			}
		}
	}
	snap.OnlineEmails = rename(snap.OnlineEmails)
	if snap.OnlineTree != nil {
		tree := make(map[string][]string, len(snap.OnlineTree))
		for guid, emails := range snap.OnlineTree {
			tree[guid] = rename(emails)
		}
		snap.OnlineTree = tree
	}
}
