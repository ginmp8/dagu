// Copyright The Dagu Authors
// SPDX-License-Identifier: GPL-3.0-or-later

/** The query that keeps the remote node that a page's link names, or none. */
export function remoteNodeQuery(search: string): string {
  const remoteNode = new URLSearchParams(search).get('remoteNode');
  return remoteNode ? `?remoteNode=${encodeURIComponent(remoteNode)}` : '';
}
