// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

import { render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { describe, expect, it, vi } from 'vitest';

import { IncidentProviderType } from '@/api/v1/schema';
import { AppBarContext } from '@/contexts/AppBarContext';

const mocks = vi.hoisted(() => {
  vi.stubGlobal('getConfig', () => ({
    apiURL: '/api/v1',
    authMode: 'builtin',
  }));
  return { canManage: false, data: undefined as unknown };
});

vi.mock('@/contexts/AuthContext', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/contexts/AuthContext')>()),
  useCanManageIncidentProviders: () => mocks.canManage,
}));

vi.mock('@/hooks/api', () => ({
  useClient: () => ({ PUT: vi.fn() }),
  useQuery: () => ({ data: mocks.data, isLoading: false, mutate: vi.fn() }),
}));

vi.mock('@/components/ui/simple-toast', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/components/ui/simple-toast')>()),
  useSimpleToast: () => ({ showToast: vi.fn() }),
}));

import IncidentsPage, { IncidentPoliciesPage, IncidentProvidersPage } from '..';
import { WithNamespacesOn } from '@/test/namespaces';

function renderPage() {
  const setTitle = vi.fn();

  render(
    <MemoryRouter>
      <AppBarContext.Provider value={{ setTitle } as never}>
        <IncidentsPage />
      </AppBarContext.Provider>
    </MemoryRouter>
  );

  return { setTitle };
}

describe('IncidentsPage', () => {
  it('renders connection and routing setup links in order', () => {
    const { setTitle } = renderPage();

    expect(screen.getByRole('heading', { name: /^incidents$/i })).toBeVisible();
    const connectionsLink = screen.getByRole('link', {
      name: /^connections/i,
    });
    const routingLink = screen.getByRole('link', { name: /^routing/i });
    expect(connectionsLink).toHaveAttribute('href', '/incident-providers');
    expect(routingLink).toHaveAttribute('href', '/incident-policies');
    expect(
      connectionsLink.compareDocumentPosition(routingLink) &
        Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy();
    expect(
      screen.getByText('Connect PagerDuty or SolarWinds Incident Response.')
    ).toBeVisible();
    expect(
      screen.getByText('Choose where incidents of the selected namespace go.')
    ).toBeVisible();
    expect(setTitle).toHaveBeenCalledWith('Incidents');
  });
});

describe('IncidentPoliciesPage', () => {
  // The selected namespace's routing has no Global or workspace layer.
  it('names the selected namespace', () => {
    render(
      <MemoryRouter>
        <AppBarContext.Provider
          value={{ setTitle: vi.fn(), selectedRemoteNode: 'local' } as never}
        >
          <WithNamespacesOn>
            <IncidentPoliciesPage />
          </WithNamespacesOn>
        </AppBarContext.Provider>
      </MemoryRouter>
    );

    expect(screen.getByText('Payments namespace')).toBeVisible();
    expect(screen.queryByText('Global')).not.toBeInTheDocument();
    expect(screen.queryByText('Workspace')).not.toBeInTheDocument();
  });
});

describe('IncidentProvidersPage', () => {
  const provider = {
    id: 'on-call',
    name: 'On-call',
    type: IncidentProviderType.pagerduty,
    enabled: true,
  };

  function renderProviders() {
    render(
      <MemoryRouter>
        <AppBarContext.Provider
          value={{ setTitle: vi.fn(), selectedRemoteNode: 'local' } as never}
        >
          <IncidentProvidersPage />
        </AppBarContext.Provider>
      </MemoryRouter>
    );
  }

  it('shows a manager of the namespace every control', () => {
    mocks.canManage = true;
    mocks.data = {
      providers: [
        {
          ...provider,
          pagerDuty: { routingKeyConfigured: true, routingKeyPreview: 'ab…yz' },
        },
      ],
    };
    renderProviders();

    for (const name of [
      'Add connection',
      'Test',
      'Save',
      'Delete incident connection',
    ]) {
      expect(screen.getByRole('button', { name })).toBeEnabled();
    }
    expect(screen.getByText('Secret configured (ab…yz)')).toBeVisible();
  });

  // The server sends such a user the name and type alone, so the page must
  // not say that the secret is missing.
  it('shows the name and type alone to others', () => {
    mocks.canManage = false;
    mocks.data = { providers: [provider] };
    renderProviders();

    expect(screen.getByRole('heading', { name: 'On-call' })).toBeVisible();
    expect(screen.getByText('PagerDuty')).toBeVisible();
    expect(screen.queryByRole('button')).not.toBeInTheDocument();
    expect(screen.queryByRole('textbox')).not.toBeInTheDocument();
    expect(screen.queryByText('Secret not configured')).not.toBeInTheDocument();
  });
});
