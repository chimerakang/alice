// Package locales provides the translation files shipped with Alice.
package locales

import "embed"

// Bundles contains the translations for this build.
//
//go:embed *.json
var Bundles embed.FS
