// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

package migration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dagucloud/dagu/v3/internal/cmn/config"
	"github.com/dagucloud/dagu/v3/internal/namespace"
	"github.com/dagucloud/dagu/v3/internal/persis"
	persisfile "github.com/dagucloud/dagu/v3/internal/persis/file"
	"github.com/dagucloud/dagu/v3/internal/persis/file/namespaceregistry"
)

// channelIDPrefix starts the record IDs of the notification channels among
// those of a namespace's notifications.
const channelIDPrefix = "channels/"

// channelsPlanner returns the planner that gives each namespace but the
// default one a copy, with the same ID, of every notification channel that
// its rules name, and returns the moves of channels that an earlier release
// left where v2 keeps them into the default namespace. The copies are written
// while planning, once held confirms that this process still holds the
// migration lock. They follow from the rules that each namespace has, so a
// killed attempt resumes with the same result.
func channelsPlanner(cfg *config.Config, held func() error) func(context.Context) ([]move, error) {
	return func(ctx context.Context) ([]move, error) {
		paths, err := persisfile.NamespaceStorePaths(cfg, namespace.DefaultName)
		if err != nil {
			return nil, err
		}
		channels := make(map[string]*persis.Record)
		for _, backend := range []*persisfile.Backend{persisfile.NewBackend(cfg.Paths), persisfile.NewNamespaceBackend(paths)} {
			records, err := listRecords(ctx, backend.Collection(persis.CollectionNotifications))
			if err != nil {
				return nil, err
			}
			for _, rec := range records {
				var stored storedNotification
				if strings.HasPrefix(rec.ID, channelIDPrefix) && persis.Decode(rec, &stored) == nil {
					channels[stored.ID] = rec
				}
			}
		}
		namespaces, err := namespaceregistry.New(cfg.Paths.DataDir).List(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range namespaces {
			if p.Name == namespace.DefaultName {
				continue
			}
			if err := copyChannels(ctx, cfg, channels, p.Name, held); err != nil {
				return nil, fmt.Errorf("give namespace %s its notification channels: %w", p.Name, err)
			}
		}
		from := persisfile.V2RecordsDir(cfg, persis.CollectionNotifications, channelIDPrefix)
		to := persisfile.NamespaceCollectionDir(paths, persis.CollectionNotifications)
		return planDir(persisfile.V2StateDir{V2: from, Dir: filepath.Join(to, filepath.Base(from))}, nil)
	}
}

// copyChannels writes each of channels, by ID, that the rules of the namespace
// called name name into the namespace, which keeps one it has already. The
// records are copied as they are, so that their encrypted values stay readable.
func copyChannels(ctx context.Context, cfg *config.Config, channels map[string]*persis.Record, name string, held func() error) error {
	paths, err := persisfile.NamespaceStorePaths(cfg, name)
	if err != nil {
		return err
	}
	col := persisfile.NewNamespaceBackend(paths).Collection(persis.CollectionNotifications)
	records, err := listRecords(ctx, col)
	if err != nil {
		return err
	}
	used := make(map[string]struct{})
	for _, rec := range records {
		var stored storedNotification
		if err := persis.Decode(rec, &stored); err != nil {
			continue
		}
		for _, id := range stored.channelIDs() {
			used[id] = struct{}{}
		}
	}
	guarded := persis.WithWriteGuard(ctx, held)
	for _, id := range slices.Sorted(maps.Keys(used)) {
		channel, ok := channels[id]
		if !ok {
			continue
		}
		if err := col.Create(guarded, channel); err != nil && !errors.Is(err, persis.ErrConflict) {
			return fmt.Errorf("write channel %s: %w", id, err)
		}
	}
	return nil
}

// storedNotification is what the record of a notification channel, or of the
// rules of a namespace or a DAG, tells of channels. It leaves out the
// destination of a channel, which may not decrypt.
type storedNotification struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	DAGName string `json:"dagName"`
	// Routes are the rules of a namespace, and Subscriptions those of a DAG.
	Routes        []storedRule `json:"routes"`
	Subscriptions []storedRule `json:"subscriptions"`
}

type storedRule struct {
	ChannelID string `json:"channelId"`
}

// channelIDs returns the IDs of the channels that the rules name, those of
// rules that are off included.
func (s storedNotification) channelIDs() []string {
	var ids []string
	for _, rule := range slices.Concat(s.Routes, s.Subscriptions) {
		ids = append(ids, rule.ChannelID)
	}
	return ids
}
