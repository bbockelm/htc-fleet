import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { bin, repoRoot } from './paths';

// Builds the programs under test. The web interface must be staged in
// internal/fleetd/webui/dist first.
export default function globalSetup(): void {
  if (process.env.E2E_SKIP_BUILD) return;
  if (!process.env.E2E_FLEETD && !fs.existsSync(path.join(repoRoot, 'internal/fleetd/webui/dist/index.html'))) {
    throw new Error('internal/fleetd/webui/dist has no web interface; build web/ and copy web/out there');
  }
  fs.mkdirSync(bin, { recursive: true });
  const env = { ...process.env, CGO_ENABLED: '0' };
  const go = (...args: string[]) => execFileSync('go', ['build', '-o', bin, ...args], { cwd: repoRoot, env, stdio: 'inherit' });
  if (!process.env.E2E_FLEETD) go('-tags', 'embed_frontend', './cmd/htc-fleetd');
  go('./e2e/fleetd/testhost', './cmd/htc-release');
}
