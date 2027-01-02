// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

import { FileArchive } from 'lucide-react';
import { useState } from 'react';
import type { components } from '@/api/v1/schema';
import { Button } from '@/components/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { useI18n } from '@/i18n/I18nProvider';
import { getEventHandlers } from '../../lib/getEventHandlers';

type DAGRunDetails = components['schemas']['DAGRunDetails'];

/**
 * Whether the ZIP of the run can include logs of sub-runs. Those that
 * dag.enqueue queued are runs of their own, which it never includes.
 */
function hasSubRunLogs(dagRun: DAGRunDetails): boolean {
  return [...(dagRun.nodes ?? []), ...getEventHandlers(dagRun)].some(
    (node) =>
      node.step.executorConfig?.type !== 'dag_enqueue' &&
      (node.subRuns?.length ?? 0) + (node.subRunsRepeated?.length ?? 0) > 0
  );
}

/**
 * Downloads the step logs of a run as a ZIP. For a run with sub-runs, the
 * button opens a menu that asks whether to include their logs.
 */
export function StepLogsZipButton({
  dagRun,
  disabled,
  onDownload,
}: {
  dagRun?: DAGRunDetails;
  disabled: boolean;
  onDownload(includeSubRuns: boolean): Promise<void>;
}) {
  const { ts } = useI18n();
  // A busy button is not disabled, which would take the keyboard focus from it.
  const [busy, setBusy] = useState(false);
  const [menuOpen, setMenuOpen] = useState(false);
  const withMenu = !!dagRun && hasSubRunLogs(dagRun);

  const download = async (includeSubRuns: boolean) => {
    if (busy) return;
    setBusy(true);
    try {
      await onDownload(includeSubRuns);
    } finally {
      setBusy(false);
    }
  };

  const button = (
    <Button
      size="icon-sm"
      variant="outline"
      className="aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
      onClick={withMenu ? undefined : () => download(false)}
      disabled={disabled}
      aria-disabled={busy || undefined}
      title={ts('Download step logs (ZIP)')}
    >
      <FileArchive className="h-4 w-4" />
    </Button>
  );
  if (!withMenu) return button;
  return (
    <DropdownMenu
      open={menuOpen}
      onOpenChange={(open) => setMenuOpen(open && !busy)}
    >
      <DropdownMenuTrigger asChild>{button}</DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuItem onSelect={() => download(false)}>
          {ts('Step logs of this run')}
        </DropdownMenuItem>
        <DropdownMenuItem onSelect={() => download(true)}>
          {ts('Step logs of this run and its sub-runs')}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
