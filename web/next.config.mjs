// A production build is a static export, which the Go server embeds (see
// internal/fleetd/webui). `next dev` forwards what the server answers to a
// service on port 8380, where `htc-fleetd demo` listens.
const backend = process.env.FLEETD_URL ?? 'http://localhost:8380';

/** @type {import('next').NextConfig} */
const nextConfig =
  process.env.NODE_ENV === 'production'
    ? { output: 'export' }
    : {
        async rewrites() {
          return ['/web/:path*', '/login', '/login/:path*'].map((source) => ({ source, destination: backend + source }));
        },
      };

export default nextConfig;
