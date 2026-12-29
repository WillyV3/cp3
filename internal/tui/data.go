package tui

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	peers "github.com/WillyV3/cp3"
)

// Backend is the narrow consumer-defined interface cp3 tui needs. *peers.Client
// satisfies it implicitly without knowing tui exists.
type Backend interface {
	Peers(ctx context.Context) ([]peers.Peer, error)
	Consumers(ctx context.Context) ([]peers.ConsumerStatus, error)
	Watch(ctx context.Context, fromStart bool, fn func(peers.Envelope)) error
	Send(ctx context.Context, m peers.Message) (peers.DeliveryStatus, error)
}

// Row is one peer on the unified roster (presence UNION inboxes-with-mail).
type Row struct {
	Name         string
	Up           bool
	Pending      uint64
	Machine      string
	Runtime      string
	Cwd          string
	Session      string
	State        string
	Summary      string
	Title        string
	Version      string
	Behind       bool
	TargetVer    string
	LastDelivery *time.Time
}

// EffectiveSummary returns deliberate Summary first, else scraped Title.
func (r Row) EffectiveSummary() string {
	if r.Summary != "" {
		return r.Summary
	}
	return r.Title
}

func isReleaseVersion(v string) bool {
	return len(v) > 0 && v[0] >= '0' && v[0] <= '9'
}

func versionLess(a, b string) bool {
	if a == b || b == "" {
		return false
	}
	if a == "" {
		return true
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// TargetVersion returns the newest release version across localVersion and list.
func TargetVersion(localVersion string, list []peers.Peer) string {
	best := ""
	if isReleaseVersion(localVersion) {
		best = localVersion
	}
	for _, p := range list {
		if isReleaseVersion(p.Version) && versionLess(best, p.Version) {
			best = p.Version
		}
	}
	return best
}

// PeerBehind reports whether peerVer is older than target (excluding "dev").
func PeerBehind(peerVer, target string) bool {
	if target == "" || peerVer == "dev" {
		return false
	}
	return versionLess(peerVer, target)
}

func rowRank(r Row) int {
	switch {
	case r.State == "blocked" || r.State == "error":
		return 0
	case !r.Up && r.Pending > 0:
		return 1
	case r.Pending > 0:
		return 2
	case r.State == "working":
		return 3
	case r.Up:
		return 4
	default:
		return 5
	}
}

// BuildRows joins live presence with inbox consumers and sorts by operator urgency:
// blocked/error first, then down peers holding unread mail, then live peers with
// pending mail, then working, then idle/done alphabetically.
func BuildRows(list []peers.Peer, cons []peers.ConsumerStatus, localVersion string) []Row {
	target := TargetVersion(localVersion, list)
	byName := make(map[string]*Row, len(list))
	for _, p := range list {
		byName[p.Agent] = &Row{
			Name:      p.Agent,
			Up:        true,
			Machine:   p.Machine,
			Runtime:   p.Runtime,
			Cwd:       p.Cwd,
			Session:   p.Session,
			State:     p.State,
			Summary:   p.Summary,
			Title:     p.Title,
			Version:   p.Version,
			Behind:    PeerBehind(p.Version, target),
			TargetVer: target,
		}
	}
	for _, cs := range cons {
		name, ok := strings.CutPrefix(cs.Name, "inbox-")
		if !ok {
			continue
		}
		r := byName[name]
		if r == nil {
			r = &Row{Name: name, TargetVer: target}
			byName[name] = r
		}
		r.Pending = cs.Pending
		r.LastDelivery = cs.LastDelivery
	}
	out := make([]Row, 0, len(byName))
	for _, r := range byName {
		if r.Up || r.Pending > 0 {
			out = append(out, *r)
		}
	}
	slices.SortFunc(out, func(a, b Row) int {
		if c := cmp.Compare(rowRank(a), rowRank(b)); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// ReceiptState summarizes how far one message got.
type ReceiptState struct {
	ShownTS   int64
	ShownBy   string
	RepliedTS int64
	RepliedBy string
	ReplyID   string
}

// ThreadEntry is one message on the log together with its correlated receipts.
type ThreadEntry struct {
	Message peers.Message
	Receipt ReceiptState
}

// FirehoseEntry is one human-formatted event line from the PEERS stream.
type FirehoseEntry struct {
	TS     int64
	Kind   peers.EventType
	Actor  string
	Detail string
}

// LogStore accumulates stream envelopes safely across background Watch and UI
// renders. Its zero value is ready to use.
type LogStore struct {
	mu       sync.RWMutex
	seenEnv  map[string]bool
	envOrder []string
	msgOrder []string
	messages map[string]peers.Message
	msgEnvs  map[string][]string
	receipts map[string]ReceiptState
	firehose []FirehoseEntry
}

const (
	maxMessages        = 2000
	maxSeenEnvs        = maxMessages * 4
	maxFirehoseEntries = 300
)

// Ingest folds one Envelope into the store. Duplicate envelope IDs are ignored.
func (s *LogStore) Ingest(e peers.Envelope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenEnv == nil {
		s.seenEnv = make(map[string]bool)
		s.messages = make(map[string]peers.Message)
		s.msgEnvs = make(map[string][]string)
		s.receipts = make(map[string]ReceiptState)
	}
	if e.ID != "" {
		if s.seenEnv[e.ID] {
			return
		}
		s.seenEnv[e.ID] = true
		s.envOrder = append(s.envOrder, e.ID)
		if len(s.envOrder) > maxSeenEnvs {
			excess := len(s.envOrder) - maxSeenEnvs
			for _, oldEnv := range s.envOrder[:excess] {
				delete(s.seenEnv, oldEnv)
			}
			copy(s.envOrder, s.envOrder[excess:])
			clear(s.envOrder[maxSeenEnvs:])
			s.envOrder = s.envOrder[:maxSeenEnvs]
		}
	}

	detail := ""
	switch e.Type {
	case peers.EventMessage:
		var m peers.Message
		if json.Unmarshal(e.Data, &m) == nil && m.ID != "" {
			if m.TS == 0 {
				m.TS = e.TS
			}
			if _, exists := s.messages[m.ID]; !exists {
				s.msgOrder = append(s.msgOrder, m.ID)
			}
			s.messages[m.ID] = m
			if e.ID != "" {
				s.msgEnvs[m.ID] = append(s.msgEnvs[m.ID], e.ID)
			}
			if m.ReplyTo != "" {
				if _, ok := s.messages[m.ReplyTo]; ok {
					rc := s.receipts[m.ReplyTo]
					if rc.RepliedTS == 0 {
						rc.RepliedTS = m.TS
						rc.RepliedBy = m.From
						rc.ReplyID = m.ID
						s.receipts[m.ReplyTo] = rc
					}
				}
			}
			s.evictMessagesLocked()
			first, _, _ := strings.Cut(strings.TrimSpace(m.Content), "\n")
			detail = fmt.Sprintf("%s → %s  %s", m.From, m.To, truncatePlain(first, 64))
		}
	case peers.EventReceipt:
		var r peers.Receipt
		if json.Unmarshal(e.Data, &r) == nil && r.ID != "" {
			ts := r.TS
			if ts == 0 {
				ts = e.TS
			}
			_, haveMsg := s.messages[r.ID]
			cur := s.receipts[r.ID]
			switch r.State {
			case "shown":
				if haveMsg && cur.ShownTS == 0 {
					cur.ShownTS = ts
					cur.ShownBy = r.By
				}
				detail = fmt.Sprintf("shown %s by %s", shortID(r.ID), r.By)
			case "replied":
				if haveMsg && cur.RepliedTS == 0 {
					cur.RepliedTS = ts
					cur.RepliedBy = r.By
					cur.ReplyID = r.ReplyID
				}
				detail = fmt.Sprintf("replied %s by %s", shortID(r.ID), r.By)
			}
			if haveMsg {
				s.receipts[r.ID] = cur
				if e.ID != "" {
					s.msgEnvs[r.ID] = append(s.msgEnvs[r.ID], e.ID)
				}
			}
		}
	case peers.EventRegister:
		var p peers.Peer
		if json.Unmarshal(e.Data, &p) == nil {
			why := cmp.Or(p.Why, "start")
			detail = fmt.Sprintf("%s@%s (%s)", p.Agent, cmp.Or(p.Machine, "-"), why)
		}
	case peers.EventDeregister:
		detail = e.Actor + " left"
	default:
		detail = string(e.Data)
	}

	s.firehose = append(s.firehose, FirehoseEntry{
		TS:     e.TS,
		Kind:   e.Type,
		Actor:  e.Actor,
		Detail: detail,
	})
	if len(s.firehose) > maxFirehoseEntries {
		s.firehose = slices.Clone(s.firehose[len(s.firehose)-maxFirehoseEntries:])
	}
}

func (s *LogStore) evictMessagesLocked() {
	if len(s.msgOrder) <= maxMessages {
		return
	}
	excess := len(s.msgOrder) - maxMessages
	for _, oldID := range s.msgOrder[:excess] {
		delete(s.messages, oldID)
		delete(s.receipts, oldID)
		for _, envID := range s.msgEnvs[oldID] {
			delete(s.seenEnv, envID)
		}
		delete(s.msgEnvs, oldID)
		delete(s.seenEnv, oldID)
	}
	copy(s.msgOrder, s.msgOrder[excess:])
	clear(s.msgOrder[maxMessages:])
	s.msgOrder = s.msgOrder[:maxMessages]
}

// ThreadFor returns all messages sent to or from agent in log order, with
// receipt states attached.
func (s *LogStore) ThreadFor(agent string) []ThreadEntry {
	if agent == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ThreadEntry
	for _, id := range s.msgOrder {
		m := s.messages[id]
		if m.From == agent || m.To == agent {
			out = append(out, ThreadEntry{Message: m, Receipt: s.receipts[id]})
		}
	}
	return out
}

// Firehose returns the most recent limit events in chronological order.
func (s *LogStore) Firehose(limit int) []FirehoseEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit >= len(s.firehose) {
		return slices.Clone(s.firehose)
	}
	return slices.Clone(s.firehose[len(s.firehose)-limit:])
}

// Counts returns total messages and receipts ingested so far.
func (s *LogStore) Counts() (msgs, shown, replied int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	msgs = len(s.msgOrder)
	for _, id := range s.msgOrder {
		rc := s.receipts[id]
		if rc.ShownTS > 0 {
			shown++
		}
		if rc.RepliedTS > 0 {
			replied++
		}
	}
	return msgs, shown, replied
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func truncatePlain(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-1]) + "…"
}
