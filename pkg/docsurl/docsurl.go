// Package docsurl holds the root of the published user documentation, so the
// CLI's help links and the MCP surface's reference lines name one URL.
package docsurl

// Base is the published documentation root, the site_url in docs/mkdocs.yml.
// Page paths are appended to it (e.g. Base + "forming/").
const Base = "https://getjennah.alphaus.cloud/docs/"
