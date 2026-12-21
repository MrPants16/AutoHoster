package web

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"rsc.io/qr"
)

// qrQuietZone is the empty border (in modules) scanners need around a code.
const qrQuietZone int = 4

// QRCodeSVG draws text (e.g. an otpauth:// link) as an inline SVG QR code.
// It is made on the server, so the 2FA secret never leaves the dashboard
// (no QR web service, no JavaScript library). The SVG uses no style
// attributes; its colors come from the qr-code class in app.css.
func QRCodeSVG(text string, label string) (templ.Component, error) {
	var code *qr.Code
	var err error
	code, err = qr.Encode(text, qr.M)
	if err != nil {
		return nil, fmt.Errorf("web: QR code: %w", err)
	}
	var size int = code.Size + 2*qrQuietZone
	var path strings.Builder
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; {
			if !code.Black(x, y) {
				x++
				continue
			}
			var start int = x
			for x < code.Size && code.Black(x, y) {
				x++
			}
			// One rectangle per horizontal run of dark modules.
			fmt.Fprintf(&path, "M%d %dh%dv1h-%dz", start+qrQuietZone, y+qrQuietZone, x-start, x-start)
		}
	}
	var svg string = `<svg class="qr-code" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ` +
		strconv.Itoa(size) + " " + strconv.Itoa(size) + `" role="img" aria-label="` +
		templ.EscapeString(label) + `" shape-rendering="crispEdges"><path fill="currentColor" d="` +
		path.String() + `"/></svg>`
	return templ.Raw(svg), nil
}
