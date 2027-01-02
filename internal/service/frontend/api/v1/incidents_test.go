// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

package api_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dagucloud/dagu/v3/api/v1"
	"github.com/dagucloud/dagu/v3/internal/license"
	"github.com/dagucloud/dagu/v3/internal/persis/file"
	"github.com/dagucloud/dagu/v3/internal/service/frontend"
	"github.com/dagucloud/dagu/v3/internal/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIncidentManagement_RequireActiveLicense(t *testing.T) {
	t.Parallel()

	server := test.SetupServer(t)
	server.Client().Get("/api/v1/incident-providers").
		ExpectStatus(http.StatusForbidden).Send(t)
}

func TestIncidentManagement_RefusesFreePlan(t *testing.T) {
	t.Parallel()

	server := test.SetupServer(t,
		test.WithServerOptions(frontend.WithLicenseManager(license.NewFreeTestManager())),
	)
	server.Client().Get("/api/v1/incident-providers").
		ExpectStatus(http.StatusForbidden).Send(t)
}

func TestIncidentManagement_AcceptsExistingLicenseWithoutFeatureClaim(t *testing.T) {
	t.Parallel()

	server := test.SetupServer(t,
		test.WithServerOptions(frontend.WithLicenseManager(license.NewTestManager())),
	)
	resp := server.Client().Get("/api/v1/incident-providers").
		ExpectStatus(http.StatusOK).Send(t)

	var result api.IncidentProviderListResponse
	resp.Unmarshal(t, &result)
	assert.Empty(t, result.Providers)
}

// onCallProvider is an incident provider that cannot be reached, since nothing
// listens on port 1.
func onCallProvider(t *testing.T, name string) api.IncidentProviderInput {
	t.Helper()
	return onCallProviderAt(t, name, "http://127.0.0.1:1")
}

// onCallProviderAt is an incident provider whose endpoint is at address, with
// a token in its path.
func onCallProviderAt(t *testing.T, name, address string) api.IncidentProviderInput {
	t.Helper()
	var input api.IncidentProviderInput
	require.NoError(t, input.FromIncidentSolarWindsProviderInputEnvelope(api.IncidentSolarWindsProviderInputEnvelope{
		Name:    name,
		Type:    api.IncidentSolarWindsProviderInputEnvelopeTypeSolarwindsIncidentResponse,
		Enabled: true,
		SolarWinds: api.IncidentSolarWindsProviderInput{
			WebhookUrl:          new(address + "/hooks/secret-token"),
			AllowInsecureHttp:   new(true),
			AllowPrivateNetwork: new(true),
		},
	}))
	return input
}

// A manager of a namespace adds, sees, changes, tests, and deletes its
// incident providers. A developer of it sees a provider's name and type, never
// its URL or a preview of it, and a manager of another namespace sees nothing
// (Spec 102 "Roles").
func TestIncidentManagement_ProvidersNeedNamespaceRole(t *testing.T) {
	t.Parallel()

	server, adminToken := setupNamespaceDAGsServer(t)
	key := func(namespace string, role api.UserRole) string {
		return createAPIKey(t, server, adminToken, newNamespaceAPIKeyRequest(namespace+"-"+string(role),
			api.NamespaceGrant{Namespace: namespace, Role: role})).Key
	}
	manager, developer, other := key("infra", api.UserRoleManager), key("infra", api.UserRoleDeveloper), key("payments", api.UserRoleManager)
	const query = "?namespace=infra"

	var provider api.IncidentProvider
	server.Client().Post("/api/v1/incident-providers"+query, onCallProvider(t, "On-call")).
		WithBearerToken(manager).ExpectStatus(http.StatusCreated).Send(t).Unmarshal(t, &provider)
	require.NotNil(t, provider.SolarWinds)
	path := "/api/v1/incident-providers/" + provider.Id

	for token, status := range map[string]int{developer: http.StatusForbidden, other: http.StatusNotFound} {
		server.Client().Post("/api/v1/incident-providers"+query, onCallProvider(t, "Mine")).
			WithBearerToken(token).ExpectStatus(status).Send(t)
		server.Client().Put(path+query, onCallProvider(t, "Mine")).WithBearerToken(token).ExpectStatus(status).Send(t)
		server.Client().Post(path+"/test"+query, nil).WithBearerToken(token).ExpectStatus(status).Send(t)
		server.Client().Delete(path + query).WithBearerToken(token).ExpectStatus(status).Send(t)
	}
	server.Client().Get(path + query).WithBearerToken(other).ExpectStatus(http.StatusNotFound).Send(t)

	// Each answer is checked on its own, since the list and the
	// detail endpoint build theirs separately.
	seenBy := func(token string) []api.IncidentProvider {
		var list api.IncidentProviderListResponse
		server.Client().Get("/api/v1/incident-providers"+query).
			WithBearerToken(token).ExpectStatus(http.StatusOK).Send(t).Unmarshal(t, &list)
		require.Len(t, list.Providers, 1)
		var fetched api.IncidentProvider
		server.Client().Get(path+query).
			WithBearerToken(token).ExpectStatus(http.StatusOK).Send(t).Unmarshal(t, &fetched)
		return append(list.Providers, fetched)
	}
	for _, seen := range seenBy(developer) {
		assert.Equal(t, "On-call", seen.Name)
		assert.Equal(t, api.IncidentProviderTypeSolarwindsIncidentResponse, seen.Type)
		assert.Nil(t, seen.SolarWinds)
	}
	for _, seen := range seenBy(manager) {
		assert.NotNil(t, seen.SolarWinds)
	}

	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no route for "+r.URL.Path, http.StatusNotFound)
	}))
	t.Cleanup(endpoint.Close)
	// A manager sees why the delivery failed, but not the saved URL, which an
	// endpoint can repeat in its answer.
	for address, cause := range map[string]string{"http://127.0.0.1:1": "dial tcp 127.0.0.1:1", endpoint.URL: "HTTP 404"} {
		server.Client().Put(path+query, onCallProviderAt(t, "Renamed", address)).
			WithBearerToken(manager).ExpectStatus(http.StatusOK).Send(t)
		var sent api.TestIncidentProviderResponse
		server.Client().Post(path+"/test"+query, nil).
			WithBearerToken(manager).ExpectStatus(http.StatusOK).Send(t).Unmarshal(t, &sent)
		require.NotNil(t, sent.Result.Error)
		assert.Contains(t, *sent.Result.Error, cause)
		assert.NotContains(t, *sent.Result.Error, "secret-token")
	}

	server.Client().Delete(path + query).WithBearerToken(manager).ExpectStatus(http.StatusNoContent).Send(t)
}

// An incident provider belongs to one namespace, the default one when the
// request names none, and only that namespace's routing can name it.
func TestIncidentManagement_ProvidersStayInNamespace(t *testing.T) {
	t.Parallel()

	server, token := setupNamespaceDAGsServer(t)
	create := func(query string) string {
		var provider api.IncidentProvider
		server.Client().Post("/api/v1/incident-providers"+query, onCallProvider(t, "On-call")).
			WithBearerToken(token).ExpectStatus(http.StatusCreated).Send(t).Unmarshal(t, &provider)
		return provider.Id
	}
	ids := func(query string) []string {
		var list api.IncidentProviderListResponse
		server.Client().Get("/api/v1/incident-providers"+query).
			WithBearerToken(token).ExpectStatus(http.StatusOK).Send(t).Unmarshal(t, &list)
		ids := []string{}
		for _, provider := range list.Providers {
			ids = append(ids, provider.Id)
		}
		return ids
	}
	route := func(query, provider string) int {
		return server.Client().Put("/api/v1/incident-policies/namespace"+query, api.IncidentPolicySetInput{
			Enabled:  true,
			Policies: []api.IncidentPolicyInput{{ProviderId: provider, Enabled: true, Severity: api.IncidentSeverityError}},
		}).WithBearerToken(token).Send(t).Response.StatusCode()
	}
	remove := func(query, provider string) int {
		return server.Client().Delete("/api/v1/incident-providers/" + provider + query).
			WithBearerToken(token).Send(t).Response.StatusCode()
	}

	own, infra := create(""), create("?namespace=infra")
	assert.Equal(t, []string{own}, ids("?namespace=default"))
	assert.Equal(t, []string{infra}, ids("?namespace=infra"))
	assert.Empty(t, ids("?namespace=payments"))
	assert.Equal(t, http.StatusNotFound, remove("?namespace=payments", infra))

	assert.Equal(t, http.StatusNotFound, route("", infra))
	assert.Equal(t, http.StatusOK, route("?namespace=infra", infra))
	assert.Equal(t, http.StatusConflict, remove("?namespace=infra", infra))
	assert.Equal(t, http.StatusNoContent, remove("", own))
}

// Deleting a provider fails closed: while the namespace's policies cannot be
// read, the provider stays. Those of another namespace take no part.
func TestIncidentManagement_ProviderDeleteNeedsReadablePolicies(t *testing.T) {
	t.Parallel()

	server, token := setupNamespaceDAGsServer(t)
	paths, err := file.NamespaceStorePaths(server.Config, "infra")
	require.NoError(t, err)
	policies := filepath.Join(paths.SettingsDir, "incidents", "policies", "global.json")
	for _, tt := range []struct {
		query            string
		deleted, fetched int
	}{
		{"?namespace=infra", http.StatusInternalServerError, http.StatusOK},
		{"", http.StatusNoContent, http.StatusNotFound},
	} {
		var provider api.IncidentProvider
		server.Client().Post("/api/v1/incident-providers"+tt.query, onCallProvider(t, "On-call")).
			WithBearerToken(token).ExpectStatus(http.StatusCreated).Send(t).Unmarshal(t, &provider)
		require.NoError(t, os.MkdirAll(filepath.Dir(policies), 0o750))
		require.NoError(t, os.WriteFile(policies, []byte("{not json"), 0o600))

		path := "/api/v1/incident-providers/" + provider.Id + tt.query
		server.Client().Delete(path).WithBearerToken(token).ExpectStatus(tt.deleted).Send(t)
		server.Client().Get(path).WithBearerToken(token).ExpectStatus(tt.fetched).Send(t)
	}
}

func TestIncidentManagement_NamespaceAndDAGPolicySets(t *testing.T) {
	t.Parallel()

	server := test.SetupServer(t,
		test.WithServerOptions(frontend.WithLicenseManager(license.NewTestManager())),
	)

	routingKey := "pagerduty-routing-key"
	providerInput := api.IncidentProviderInput{}
	require.NoError(t, providerInput.FromIncidentPagerDutyProviderInputEnvelope(api.IncidentPagerDutyProviderInputEnvelope{
		Name:    "PagerDuty",
		Enabled: true,
		PagerDuty: api.IncidentPagerDutyProviderInput{
			RoutingKey: &routingKey,
		},
	}))
	providerResp := server.Client().Post("/api/v1/incident-providers", providerInput).
		ExpectStatus(http.StatusCreated).Send(t)
	var provider api.IncidentProvider
	providerResp.Unmarshal(t, &provider)
	require.NotEmpty(t, provider.Id)
	require.NotNil(t, provider.PagerDuty)
	assert.True(t, provider.PagerDuty.RoutingKeyConfigured)

	messageTemplate := "Dagu DAG {{dag.name}} failed"
	descriptionTemplate := "Run {{run.id}} failed\n{{run.link}}"
	dedupKeyTemplate := "dagu:{{workspace}}:{{dag.name}}"
	globalResp := server.Client().Put("/api/v1/incident-policies/namespace", api.IncidentPolicySetInput{
		Enabled: true,
		Policies: []api.IncidentPolicyInput{{
			Id:                  new("global-policy"),
			ProviderId:          provider.Id,
			Enabled:             true,
			Severity:            api.IncidentSeverityCritical,
			ResolveOnRecovery:   new(false),
			DedupKeyTemplate:    &dedupKeyTemplate,
			MessageTemplate:     &messageTemplate,
			DescriptionTemplate: &descriptionTemplate,
		}},
	}).ExpectStatus(http.StatusOK).Send(t)
	var globalSet api.IncidentPolicySet
	globalResp.Unmarshal(t, &globalSet)
	require.Len(t, globalSet.Policies, 1)
	assert.Equal(t, "global-policy", globalSet.Policies[0].Id)
	assert.True(t, globalSet.Policies[0].ResolveOnRecovery)
	// The namespace's routing has no scope and no parent to inherit, and a
	// route shows no deprecated dedup key template.
	var globalJSON map[string]any
	globalResp.Unmarshal(t, &globalJSON)
	assert.NotContains(t, globalJSON, "scope")
	assert.NotContains(t, globalJSON, "inheritParent")
	assert.NotContains(t, globalJSON["policies"].([]any)[0], "dedupKeyTemplate")

	dagName := "daily-report"
	createTestDAG(t, server, "", dagName)
	dagDefaultResp := server.Client().Get("/api/v1/dags/" + dagName + "/incidents").
		ExpectStatus(http.StatusOK).Send(t)
	var dagDefault api.IncidentPolicySet
	dagDefaultResp.Unmarshal(t, &dagDefault)
	assert.Equal(t, new(true), dagDefault.InheritParent)
	assert.Empty(t, dagDefault.Policies)

	dagResp := server.Client().Put("/api/v1/dags/"+dagName+"/incidents", api.IncidentPolicySetInput{
		Enabled:       true,
		InheritParent: new(false),
		Policies: []api.IncidentPolicyInput{{
			Id:                new("dag-policy"),
			ProviderId:        provider.Id,
			Enabled:           true,
			Severity:          api.IncidentSeverityError,
			ResolveOnRecovery: new(true),
		}},
	}).ExpectStatus(http.StatusOK).Send(t)
	var dagSet api.IncidentPolicySet
	dagResp.Unmarshal(t, &dagSet)
	assert.Equal(t, dagName, testValue(dagSet.DagName))
	assert.Equal(t, new(false), dagSet.InheritParent)
	require.Len(t, dagSet.Policies, 1)
	assert.Equal(t, "dag-policy", dagSet.Policies[0].Id)
	assert.Equal(t, "Dagu DAG {{dag.name}} failed", dagSet.Policies[0].MessageTemplate)

	listResp := server.Client().Get("/api/v1/incident-policies").
		ExpectStatus(http.StatusOK).Send(t)
	var list api.IncidentPolicySetListResponse
	listResp.Unmarshal(t, &list)
	require.Len(t, list.PolicySets, 2)
}
