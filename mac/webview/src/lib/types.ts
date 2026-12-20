export interface Build {
  version: string;
  commit: string;
  date: string;
  fingerprint?: string;
  binary_path?: string;
}

export type ProxyStatus = 'ok' | 'missing' | 'stale';

export interface ProxyHealth {
  status: ProxyStatus;
  needs_secrets: boolean;
  rebind?: unknown;
}

export interface ApproveStateSummary {
  diverged: boolean;
}

export type LastStartState = 'running' | 'succeeded' | 'failed' | 'cancelled';

export interface LastStart {
  state: LastStartState;
  stage?: string;
  error?: string;
  started_at: string;
  finished_at?: string;
}

export interface ProjectStatus {
  name: string;
  vm_running: boolean;
  proxy: ProxyHealth;
  orphaned?: boolean;
  mac_cwd?: string;
  approve_state?: ApproveStateSummary;
  last_start?: LastStart;
}

export interface HandshakeResponse {
  build: Build;
  proxy?: ProxyHealth;
}
