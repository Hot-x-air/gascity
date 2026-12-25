// Package dolt embeds the dolt database management pack for bundling into the gc binary.
package dolt

import "embed"

// PackFS contains the dolt pack files: pack.toml, doctor/, commands/,
// formulas/, orders/, agents/, assets/,
// and the operator guides in docs/.
//
//go:embed pack.toml docs doctor commands formulas orders agents all:assets
var PackFS embed.FS
