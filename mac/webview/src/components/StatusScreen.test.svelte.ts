import { describe, it, expect } from 'vitest';
import { render } from '@testing-library/svelte';
import StatusScreen from './StatusScreen.svelte';
import { ProjectStore } from '../lib/store.svelte';

describe('StatusScreen', () => {
  it('renders empty state when no projects', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    const { getByText } = render(StatusScreen, { store });
    expect(getByText(/No projects yet/)).toBeTruthy();
  });

  it('renders daemon-down state when unreachable', () => {
    const store = new ProjectStore();
    store.daemonReachable = false;
    const { getByText } = render(StatusScreen, { store });
    expect(getByText(/devm daemon not reachable/)).toBeTruthy();
  });

  it('renders one row per project', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    store.projects = [
      { name: 'a', vm_running: true, proxy: { status: 'ok', needs_secrets: false } },
      { name: 'b', vm_running: false, proxy: { status: 'missing', needs_secrets: false } },
    ];
    const { getByText } = render(StatusScreen, { store });
    expect(getByText('a')).toBeTruthy();
    expect(getByText('b')).toBeTruthy();
  });

  it('renders an orphaned row with the diverged approve state', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    store.projects = [
      {
        name: 'c',
        vm_running: true,
        orphaned: true,
        mac_cwd: '/Users/mike/code/devm',
        proxy: { status: 'stale', needs_secrets: false },
        approve_state: { diverged: true },
      },
    ];
    const { getByText } = render(StatusScreen, { store });
    expect(getByText('orphaned')).toBeTruthy();
    expect(getByText('stale')).toBeTruthy();
    expect(getByText('diverged')).toBeTruthy();
    expect(getByText('~/code/devm')).toBeTruthy();
  });

  it('shows a start failed badge with the error as its tooltip', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    store.projects = [
      {
        name: 'd',
        vm_running: false,
        proxy: { status: 'missing', needs_secrets: false },
        last_start: {
          state: 'failed',
          stage: 'provisioning',
          error: 'apt-get exited 100',
          started_at: '2026-12-03T10:00:00Z',
          finished_at: '2026-12-03T10:01:00Z',
        },
      },
    ];
    const { getByText } = render(StatusScreen, { store });
    expect(getByText('start failed').getAttribute('title')).toBe('apt-get exited 100');
  });

  it('shows a starting badge while a start runs', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    store.projects = [
      {
        name: 'e',
        vm_running: false,
        proxy: { status: 'missing', needs_secrets: false },
        last_start: { state: 'running', started_at: '2026-12-03T10:00:00Z' },
      },
    ];
    const { getByText, queryByText } = render(StatusScreen, { store });
    expect(getByText('starting').hasAttribute('title')).toBe(false);
    expect(queryByText('start failed')).toBeNull();
  });

  it('gives the starting badge the step it is on as its tooltip', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    store.projects = [
      {
        name: 'h',
        vm_running: true,
        proxy: { status: 'ok', needs_secrets: false },
        last_start: { state: 'running', stage: 'provisioning', started_at: '2026-12-03T10:00:00Z' },
      },
    ];
    const { getByText } = render(StatusScreen, { store });
    expect(getByText('starting').getAttribute('title')).toBe('provisioning');
  });

  it('shows no start badge after a start succeeded', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    store.projects = [
      {
        name: 'f',
        vm_running: true,
        proxy: { status: 'ok', needs_secrets: false },
        last_start: {
          state: 'succeeded',
          started_at: '2026-12-03T10:00:00Z',
          finished_at: '2026-12-03T10:01:00Z',
        },
      },
    ];
    const { getByText, queryByText } = render(StatusScreen, { store });
    expect(getByText('f')).toBeTruthy();
    expect(queryByText('starting')).toBeNull();
    expect(queryByText('start failed')).toBeNull();
  });

  it('gives the start failed badge no tooltip when the start recorded no error', () => {
    const store = new ProjectStore();
    store.daemonReachable = true;
    store.projects = [
      {
        name: 'g',
        vm_running: false,
        proxy: { status: 'missing', needs_secrets: false },
        last_start: { state: 'failed', stage: 'provisioning', started_at: '2026-12-03T10:00:00Z' },
      },
    ];
    const { getByText } = render(StatusScreen, { store });
    expect(getByText('start failed').hasAttribute('title')).toBe(false);
  });
});
