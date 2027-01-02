// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

package migration

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dagucloud/dagu/v3/internal/cmn/config"
	"github.com/dagucloud/dagu/v3/internal/namespace"
	"github.com/dagucloud/dagu/v3/internal/notification"
	persisfile "github.com/dagucloud/dagu/v3/internal/persis/file"
	"github.com/dagucloud/dagu/v3/internal/persis/file/namespaceregistry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putChannel stores a Slack channel that sends to slackURL(path).
func putChannel(t *testing.T, s notification.Store, id, name, path string) {
	t.Helper()
	channel, err := notification.NormalizeChannel(&notification.Channel{
		ID: id, Name: name, Type: notification.ProviderSlack, Enabled: true,
		Slack: &notification.SlackTarget{WebhookURL: slackURL(path)},
	}, "admin")
	require.NoError(t, err)
	require.NoError(t, s.SaveChannel(context.Background(), channel))
}

// putDAGRule stores the rules of dag, one that sends to the channel.
func putDAGRule(t *testing.T, s notification.Store, dag, channelID string, enabled bool) {
	t.Helper()
	settings, err := notification.NewSettings(dag, "admin")
	require.NoError(t, err)
	settings.Subscriptions = []notification.Subscription{{ID: "s", ChannelID: channelID, Enabled: enabled}}
	require.NoError(t, s.Save(context.Background(), settings))
}

func slackURL(path string) string { return "https://hooks.slack.com/services/" + path }

// openNotifications opens the notification store of the namespace called name.
func openNotifications(t *testing.T, cfg *config.Config, name string) notification.Store {
	t.Helper()
	settings, err := persisfile.NewNamespaceSettings(cfg, persisfile.NewServerStores(cfg), name)
	require.NoError(t, err)
	notifications, err := settings.NotificationStore()
	require.NoError(t, err)
	return notifications
}

// channelURLs maps the ID of each channel of s to where it sends.
func channelURLs(t *testing.T, s notification.Store) map[string]string {
	t.Helper()
	channels, err := s.ListChannels(context.Background())
	require.NoError(t, err)
	urls := make(map[string]string)
	for _, channel := range channels {
		urls[channel.ID] = channel.Slack.WebhookURL
	}
	return urls
}

// channelsInstall returns a workspace install whose workspaces share the
// channel shared: billing through the global routes, and con through a rule of
// its DAG that is off. The DAG of billing names the channel billing, and no
// rule names the channel unused.
func channelsInstall(t *testing.T) *workspaceInstall {
	t.Helper()
	ctx := context.Background()
	in := newWorkspaceInstall(t)
	v2 := newV2Settings(t, in.cfg).notifications
	for _, id := range []string{"shared", "billing", "default", "unused"} {
		putChannel(t, v2, id, id, id)
	}
	require.NoError(t, v2.SaveRouteSet(ctx, &notification.RouteSet{
		ID: "g", Scope: notification.RouteScopeGlobal, Enabled: true,
		Routes: []notification.Route{{ID: "r", ChannelID: "shared", Enabled: true}},
	}))
	require.NoError(t, v2.SaveRouteSet(ctx, &notification.RouteSet{
		ID: "c", Scope: notification.RouteScopeWorkspace, Workspace: "con", Enabled: true,
	}))
	putDAGRule(t, v2, "invoices", "billing", true)
	putDAGRule(t, v2, "deploy", "shared", false)
	putDAGRule(t, v2, "cleanup", "default", true)
	require.NoError(t, v2.SaveWorkspaceSettings(ctx, &notification.WorkspaceSettings{
		SMTP: &notification.SMTPConfig{Host: "smtp.example.com", Password: "smtp-secret"},
	}))
	return in
}

// requireChannels requires the channels of channelsInstall in the namespaces
// whose rules name them, each of them in the default namespace, and the mail
// settings where v2 keeps them.
func requireChannels(t *testing.T, cfg *config.Config) {
	t.Helper()
	assert.Equal(t, map[string]string{
		"shared": slackURL("shared"), "billing": slackURL("billing"),
		"default": slackURL("default"), "unused": slackURL("unused"),
	}, channelURLs(t, openNotifications(t, cfg, namespace.DefaultName)))
	assert.Equal(t, map[string]string{"shared": slackURL("shared"), "billing": slackURL("billing")}, channelURLs(t, openNotifications(t, cfg, "billing")))
	assert.Equal(t, map[string]string{"shared": slackURL("shared")}, channelURLs(t, openNotifications(t, cfg, "con-2")))

	dir := filepath.Join(cfg.Paths.DataDir, "notifications")
	assert.FileExists(t, filepath.Join(dir, "workspace.json"))
	assert.NoDirExists(t, filepath.Join(dir, "channels"))
	mail, err := openNotifications(t, cfg, "billing").GetWorkspaceSettings(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "smtp-secret", mail.SMTP.Password)
}

// The default namespace gets every channel, and each namespace made from a
// workspace a copy, with the same ID and a readable destination, of those
// that its rules name. A start killed between two copies or after any move
// finishes when it runs again.
func TestRunGivesNamespacesTheirChannels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	in := channelsInstall(t)
	moves := 0
	m := newStateMigrator(t, in.cfg)
	m.afterMove = func(int) error { moves++; return nil }
	require.NoError(t, m.Run(ctx))
	requireChannels(t, in.cfg)

	for stop := 1; stop <= moves; stop++ {
		in := channelsInstall(t)
		killed := newStateMigrator(t, in.cfg)
		made := 0
		killed.afterMove = func(int) error {
			if made++; made == stop {
				return errKilled
			}
			return nil
		}
		require.ErrorIs(t, killed.Run(ctx), errKilled)
		require.NoError(t, newStateMigrator(t, in.cfg).Run(ctx), "killed after move %d", stop)
		requireChannels(t, in.cfg)
	}

	in = channelsInstall(t)
	killed := newStateMigrator(t, in.cfg)
	planned := killed.planMoves
	killed.planMoves = func(ctx context.Context, version int) ([]move, error) {
		if version != 9 {
			return planned(ctx, version)
		}
		copies := 0
		return sharedSettingsPlanner(in.cfg, notificationChannels, func() error {
			if copies++; copies == 2 {
				return errKilled
			}
			return nil
		})(ctx)
	}
	require.ErrorIs(t, killed.Run(ctx), errKilled)
	require.NoError(t, newStateMigrator(t, in.cfg).Run(ctx))
	requireChannels(t, in.cfg)
}

// An install that an earlier release gave namespaces kept the channels on the
// server. They move into the default namespace, and each other namespace gets
// those that its rules name, but one it has already.
func TestUpgradeOfNamespacesMovesChannels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := v2Install(t.TempDir())
	_, err := namespaceregistry.New(cfg.Paths.DataDir).Create(ctx, namespace.CreateInput{Name: "billing"})
	require.NoError(t, err)
	server := newV2Settings(t, cfg).notifications
	for _, id := range []string{"shared", "unused"} {
		putChannel(t, server, id, id, id)
	}
	require.NoError(t, server.SaveWorkspaceSettings(ctx, &notification.WorkspaceSettings{
		SMTP: &notification.SMTPConfig{Host: "smtp.example.com"},
	}))
	for _, name := range []string{namespace.DefaultName, "billing"} {
		require.NoError(t, openNotifications(t, cfg, name).SaveRouteSet(ctx, &notification.RouteSet{
			ID: "g", Scope: notification.RouteScopeGlobal, Enabled: true,
			Routes: []notification.Route{{ID: "r", ChannelID: "shared", Enabled: true}},
		}))
	}
	m := newStateMigrator(t, cfg)
	require.NoError(t, m.journal.writeStatus(statusFile{Progress: Progress{Phase: phaseDone}, Version: 8}))

	require.NoError(t, m.Run(ctx))

	assert.Equal(t, map[string]string{"shared": slackURL("shared"), "unused": slackURL("unused")},
		channelURLs(t, openNotifications(t, cfg, namespace.DefaultName)))
	assert.Equal(t, map[string]string{"shared": slackURL("shared")}, channelURLs(t, openNotifications(t, cfg, "billing")))
	assert.FileExists(t, filepath.Join(cfg.Paths.DataDir, "notifications", "workspace.json"))
}

// v2 gets the default namespace's version of a channel that several namespaces
// have, or that of another namespace when the default one deleted its own, and
// the channels that were added since in any namespace made from a workspace.
func TestUndoGivesBackChannels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in := channelsInstall(t)
	update(t, in.cfg)
	def, billing := openNotifications(t, in.cfg, namespace.DefaultName), openNotifications(t, in.cfg, "billing")
	putChannel(t, billing, "shared", "shared", "changed-in-billing")
	putChannel(t, def, "default", "default", "changed-in-default")
	putChannel(t, def, "added", "added", "added")
	require.NoError(t, def.DeleteChannel(ctx, "billing"))
	putChannel(t, billing, "billing", "billing", "changed-in-billing")
	putChannel(t, billing, "added-in-billing", "added-in-billing", "added-in-billing")

	_, err := NewUndo(in.cfg, &fakeServices{}).Run(ctx)
	require.NoError(t, err)

	v2 := newV2Settings(t, in.cfg).notifications
	assert.Equal(t, map[string]string{
		"shared": slackURL("shared"), "billing": slackURL("changed-in-billing"), "unused": slackURL("unused"),
		"default": slackURL("changed-in-default"), "added": slackURL("added"), "added-in-billing": slackURL("added-in-billing"),
	}, channelURLs(t, v2))
	mail, err := v2.GetWorkspaceSettings(ctx)
	require.NoError(t, err)
	assert.Equal(t, "smtp-secret", mail.SMTP.Password)
}
