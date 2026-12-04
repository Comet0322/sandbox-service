// Package runtimes holds the one source of runtime settings every replica
// runs on: the newest runtime set stored in Postgres that this build can
// read (ADR 0005). A replica's own config.yaml is only a proposal: control
// stores it at start when its runtimes_version is higher than the stored
// one, and from then on every replica, of any version, follows what is
// stored. A rollout therefore never has two sets of settings acting at
// once.
package runtimes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// PollEvery is how often a replica looks for a newer stored set.
const PollEvery = 5 * time.Second

// Store is what the source needs of Postgres.
type Store interface {
	PublishRuntimeSet(ctx context.Context, r *store.RuntimeSetRow) (bool, *store.RuntimeSetRow, error)
	RuntimeSets(ctx context.Context, maxFormat int) (newest, readable *store.RuntimeSetRow, err error)
}

// ErrSameVersionOtherContent: the file's runtimes_version is stored with
// other content. The operator changed runtimes or execd without raising it.
var ErrSameVersionOtherContent = errors.New("runtimes_version is already stored with other content")

// Publish stores the file's set when its version is higher than every
// stored one. A version stored before must hold the same content.
func Publish(ctx context.Context, st Store, local *config.RuntimeSet, namespaces []*config.Namespace, owner string, log *slog.Logger) error {
	doc, err := local.Document()
	if err != nil {
		return err
	}
	// Store only what reads back: what every replica will parse.
	if _, err := config.ParseRuntimeSet(doc, namespaces); err != nil {
		return fmt.Errorf("the runtime set does not read back, not stored: %w", err)
	}
	published, same, err := st.PublishRuntimeSet(ctx, &store.RuntimeSetRow{Version: local.Version, Format: local.Format,
		Digest: local.Digest, Document: doc, WrittenBy: owner})
	if err != nil {
		return fmt.Errorf("store the runtime set: %w", err)
	}
	switch {
	case published:
		log.Info("runtime set stored", "audit", true, "version", local.Version, "format", local.Format, "digest", short(local.Digest))
	case same == nil:
		log.Info("runtime set not stored: a higher version is", "version", local.Version)
	case same.Digest != local.Digest:
		return fmt.Errorf("%w: version %d was stored by %s at %s with digest %.12s, this config.yaml has %.12s; "+
			"raise runtimes_version to store this content (a rollback is the old content with a new version)",
			ErrSameVersionOtherContent, local.Version, same.WrittenBy, same.WrittenAt.UTC().Format(time.RFC3339), same.Digest, local.Digest)
	}
	return nil
}

// Status is what a replica runs on, for the admin API.
type Status struct {
	Version int64  `json:"version"`
	Format  int    `json:"format"`
	Digest  string `json:"digest"`
	// Behind says why this replica does not run the newest stored set
	// (written in a newer format, or not valid here); empty when it does.
	// A replica that is behind keeps serving on the set it runs but leaves
	// the warm pools to the others.
	Behind string `json:"behind,omitempty"`
	// Newest is the newest stored version.
	Newest int64 `json:"newest"`
}

// Source is the set this replica runs on, refreshed from Postgres.
type Source struct {
	st         Store
	namespaces []*config.Namespace
	log        *slog.Logger
	onChange   func(*config.RuntimeSet)

	cur    atomic.Pointer[config.RuntimeSet]
	mu     sync.Mutex
	status Status
	failed map[int64]bool // versions that did not parse here, logged once
}

// New makes a source; onChange, if set, is called after each switch.
func New(st Store, namespaces []*config.Namespace, log *slog.Logger, onChange func(*config.RuntimeSet)) *Source {
	return &Source{st: st, namespaces: namespaces, log: log, onChange: onChange, failed: map[int64]bool{}}
}

// Fixed is a source that always runs set, for tests and tools.
func Fixed(set *config.RuntimeSet) *Source {
	s := &Source{failed: map[int64]bool{}}
	s.cur.Store(set)
	s.status = Status{Version: set.Version, Format: set.Format, Digest: set.Digest, Newest: set.Version}
	return s
}

// Current is the set this replica runs on; nil before the first Refresh
// that found one.
func (s *Source) Current() *config.RuntimeSet { return s.cur.Load() }

// Get is a runtime of the current set; nil when there is none.
func (s *Source) Get(name string) *config.Runtime {
	if set := s.cur.Load(); set != nil {
		return set.Runtimes[name]
	}
	return nil
}

// Behind is why this replica does not run the newest stored set; empty
// when it does. A replica behind must not reconcile warm pools.
func (s *Source) Behind() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status.Behind
}

// Status reports what this replica runs on.
func (s *Source) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Refresh reads the stored sets and switches to the newest one this build
// can read and check, if it is newer than the current one.
func (s *Source) Refresh(ctx context.Context) error {
	newest, readable, err := s.st.RuntimeSets(ctx, config.RuntimeSetFormat)
	if err != nil {
		return err
	}
	if newest == nil {
		return nil
	}
	cur := s.cur.Load()
	behind := ""
	if readable != newest {
		behind = fmt.Sprintf("version %d is in format %d; this build reads format %d at most", newest.Version, newest.Format, config.RuntimeSetFormat)
	}
	// Versions only rise: an older readable set never replaces the current.
	if readable != nil && (cur == nil || readable.Version > cur.Version) {
		set, err := config.ParseRuntimeSet(readable.Document, s.namespaces)
		switch {
		case err != nil:
			behind = fmt.Sprintf("version %d does not apply here: %v", readable.Version, err)
			if !s.failed[readable.Version] {
				s.failed[readable.Version] = true
				s.log.Error("runtime set refused", "version", readable.Version, "error", err.Error())
			}
		default:
			s.cur.Store(set)
			cur = set
			s.log.Info("runtime set in use", "audit", true, "version", set.Version, "format", set.Format, "digest", short(set.Digest))
			if s.onChange != nil {
				s.onChange(set)
			}
		}
	}
	s.mu.Lock()
	prev := s.status.Behind
	s.status = Status{Newest: newest.Version, Behind: behind}
	if cur != nil {
		s.status.Version, s.status.Format, s.status.Digest = cur.Version, cur.Format, cur.Digest
	}
	s.mu.Unlock()
	if behind != "" && behind != prev {
		s.log.Warn("runtime set behind: this replica leaves warm pools to others", "reason", behind)
	}
	return nil
}

// Wait refreshes until a set is in use, or ctx ends.
func (s *Source) Wait(ctx context.Context) error {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		if err := s.Refresh(ctx); err != nil {
			s.log.Warn("runtime sets unreadable", "error", err.Error())
		}
		if s.Current() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no runtime set stored yet (a control replica stores its config.yaml's at start): %w", ctx.Err())
		case <-t.C:
		}
	}
}

// Run refreshes every PollEvery until ctx ends.
func (s *Source) Run(ctx context.Context) {
	t := time.NewTicker(PollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("runtime sets unreadable", "error", err.Error())
			}
		}
	}
}

func short(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}
