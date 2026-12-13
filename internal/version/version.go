// Package version is the one place the version lives (the Python version kept it in two).
package version

// Version of Freeflight.
const Version = "0.2.0"

// UserAgent names Freeflight to services; some gateways refuse a library's default agent (Cloudflare 1010).
const UserAgent = "freeflight/" + Version
