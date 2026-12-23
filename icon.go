package main

import (
	_ "embed"
	"encoding/base64"
)

//go:embed icon.svg
var iconSVG []byte

// iconURI is the server icon (serverInfo.icons) as a data: URI, so clients
// never fetch anything from a remote host to show it.
var iconURI = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(iconSVG)
