/** @type {import('next').NextConfig} */
const nextConfig = {
  // Standalone output: a self-contained server bundle for a small Cloud Run
  // container image (see Dockerfile).
  output: "standalone",
  reactStrictMode: true,
  poweredByHeader: false,
  // The platform SDK speaks gRPC over node:http2, so it is loaded from
  // node_modules at runtime rather than bundled. Its runtime packages are listed
  // too, so the console's own imports of them resolve to the SDK's one copy.
  serverExternalPackages: [
    "jennah-sdk-ts",
    "@bufbuild/protobuf",
    "@connectrpc/connect",
    "@connectrpc/connect-node",
  ],
  async headers() {
    return [
      {
        source: "/:path*",
        headers: [
          { key: "X-Frame-Options", value: "DENY" },
          { key: "X-Content-Type-Options", value: "nosniff" },
          { key: "Referrer-Policy", value: "strict-origin-when-cross-origin" },
          { key: "Permissions-Policy", value: "camera=(), microphone=(), geolocation=()" },
          { key: "Content-Security-Policy", value: "frame-ancestors 'none'; base-uri 'self'" },
        ],
      },
      {
        source: "/api/:path*",
        headers: [{ key: "Cache-Control", value: "no-store" }],
      },
    ];
  },
};

export default nextConfig;
