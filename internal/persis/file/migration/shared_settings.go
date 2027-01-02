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
	"github.com/dagucloud/dagu/v3/internal/incident"
	"github.com/dagucloud/dagu/v3/internal/namespace"
	"github.com/dagucloud/dagu/v3/internal/persis"
	persisfile "github.com/dagucloud/dagu/v3/internal/persis/file"
	"github.com/dagucloud/dagu/v3/internal/persis/file/namespaceregistry"
)

// sharedSettings is a kind of setting that the workspaces of v2 share, and
// that other records of its collection name by ID.
type sharedSettings struct {
	kind       string
	collection string
	// idPrefix starts the record IDs of the settings, and dagIDPrefix those
	// of a DAG's rules or policies.
	idPrefix, dagIDPrefix string
	// named returns the IDs of the settings that a record of the collection
	// names.
	named func(*persis.Record) []string
}

var (
	notificationChannels = sharedSettings{
		kind:        "notification channel",
		collection:  persis.CollectionNotifications,
		idPrefix:    "channels/",
		dagIDPrefix: "dags/",
		named:       namedChannels,
	}
	incidentProviders = sharedSettings{
		kind:        "incident provider",
		collection:  persis.CollectionIncidents,
		idPrefix:    "providers/",
		dagIDPrefix: "policies/dags/",
		named:       namedProviders,
	}
)

// storedSetting is what the record of a shared setting, or of the rules or
// policies of a DAG, tells of itself. It leaves out the values of a shared
// setting, which may not decrypt.
type storedSetting struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	DAGName string `json:"dagName"`
}

// namedChannels returns the IDs of the notification channels that the rules
// of a namespace or a DAG name, those of rules that are off included.
func namedChannels(rec *persis.Record) []string {
	type rule struct {
		ChannelID string `json:"channelId"`
	}
	var stored struct {
		// Routes are the rules of a namespace, and Subscriptions those of a
		// DAG.
		Routes        []rule `json:"routes"`
		Subscriptions []rule `json:"subscriptions"`
	}
	if err := persis.Decode(rec, &stored); err != nil {
		return nil
	}
	var ids []string
	for _, rule := range slices.Concat(stored.Routes, stored.Subscriptions) {
		ids = append(ids, rule.ChannelID)
	}
	return ids
}

// namedProviders returns the IDs of the incident providers that the policies
// of a namespace or a DAG, those turned off included, or an open incident
// name.
func namedProviders(rec *persis.Record) []string {
	var stored struct {
		Policies []struct {
			ProviderID string `json:"providerId"`
		} `json:"policies"`
		// ProviderID and Status are those of an incident.
		ProviderID string                  `json:"providerId"`
		Status     incident.IncidentStatus `json:"status"`
	}
	if err := persis.Decode(rec, &stored); err != nil {
		return nil
	}
	var ids []string
	for _, policy := range stored.Policies {
		ids = append(ids, policy.ProviderID)
	}
	if stored.Status == incident.IncidentStatusOpen {
		ids = append(ids, stored.ProviderID)
	}
	return ids
}

// sharedSettingsPlanner returns the planner that gives each namespace but the
// default one a copy, with the same ID, of every setting of shared that its
// records name, and returns the moves of settings that an earlier release left
// where v2 keeps them into the default namespace. The copies are written while
// planning, once held confirms that this process still holds the migration
// lock. They follow from the records that each namespace has, so a killed
// attempt resumes with the same result.
func sharedSettingsPlanner(cfg *config.Config, shared sharedSettings, held func() error) func(context.Context) ([]move, error) {
	return func(ctx context.Context) ([]move, error) {
		paths, err := persisfile.NamespaceStorePaths(cfg, namespace.DefaultName)
		if err != nil {
			return nil, err
		}
		settings := make(map[string]*persis.Record)
		for _, backend := range []*persisfile.Backend{persisfile.NewBackend(cfg.Paths), persisfile.NewNamespaceBackend(paths)} {
			records, err := listRecords(ctx, backend.Collection(shared.collection))
			if err != nil {
				return nil, err
			}
			for _, rec := range records {
				var stored storedSetting
				if strings.HasPrefix(rec.ID, shared.idPrefix) && persis.Decode(rec, &stored) == nil {
					settings[stored.ID] = rec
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
			if err := copySharedSettings(ctx, cfg, shared, settings, p.Name, held); err != nil {
				return nil, fmt.Errorf("give namespace %s its copies: %w", p.Name, err)
			}
		}
		from := persisfile.V2RecordsDir(cfg, shared.collection, shared.idPrefix)
		to := persisfile.NamespaceCollectionDir(paths, shared.collection)
		return planDir(persisfile.V2StateDir{V2: from, Dir: filepath.Join(to, filepath.Base(from))}, nil)
	}
}

// copySharedSettings writes each of settings, by ID, that the records of the
// namespace called name name into the namespace, which keeps one it has
// already. The records are copied as they are, so that their encrypted values
// stay readable.
func copySharedSettings(
	ctx context.Context, cfg *config.Config, shared sharedSettings, settings map[string]*persis.Record, name string,
	held func() error,
) error {
	paths, err := persisfile.NamespaceStorePaths(cfg, name)
	if err != nil {
		return err
	}
	col := persisfile.NewNamespaceBackend(paths).Collection(shared.collection)
	records, err := listRecords(ctx, col)
	if err != nil {
		return err
	}
	used := make(map[string]struct{})
	for _, rec := range records {
		for _, id := range shared.named(rec) {
			used[id] = struct{}{}
		}
	}
	guarded := persis.WithWriteGuard(ctx, held)
	for _, id := range slices.Sorted(maps.Keys(used)) {
		setting, ok := settings[id]
		if !ok {
			continue
		}
		if err := col.Create(guarded, setting); err != nil && !errors.Is(err, persis.ErrConflict) {
			return fmt.Errorf("write %s %s: %w", shared.kind, id, err)
		}
	}
	return nil
}
