import path from 'node:path';

export const repoRoot = path.resolve(__dirname, '../..');
export const bin = path.join(__dirname, 'bin');
// E2E_FLEETD tests a binary built elsewhere, such as one from a package.
export const fleetd = process.env.E2E_FLEETD ?? path.join(bin, 'htc-fleetd');
export const testhost = path.join(bin, 'testhost');
export const release = path.join(bin, 'htc-release');
