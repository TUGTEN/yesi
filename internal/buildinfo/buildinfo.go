// Package buildinfo reports explicitly supplied build metadata.
package buildinfo

var (
	version  = "0.1.0-dev"
	revision = "unknown"
)

// Version returns the release version or the development fallback.
func Version() string { return version }

// Revision returns the source revision or the unknown fallback.
func Revision() string { return revision }

// String formats the version line for a binary, including its trailing newline.
func String(binary string) string {
	return binary + " " + Version() + " (revision: " + Revision() + ")\n"
}
