// Package web embeds the static checkout page into the binary.
package web

import "embed"

//go:embed checkout
var Checkout embed.FS
