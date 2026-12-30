package web

// HtmxConfig is the htmx configuration, put into a <meta name="htmx-config">
// tag by the layout. It keeps htmx inside the Content Security Policy and
// keeps page content out of the browser's storage:
//
//   - allowEval / allowScriptTags false: htmx never runs code from attributes
//     or from swapped-in HTML (the CSP would block it anyway).
//   - includeIndicatorStyles false: htmx would add an inline <style>, which
//     the CSP blocks; app.css styles .htmx-indicator instead.
//   - selfRequestsOnly: htmx only talks to the dashboard itself.
//   - historyCacheSize 0 + refreshOnHistoryMiss: htmx doesn't copy pages
//     (site names, ports, …) into localStorage; Back reloads from the server.
//   - methodsThatUseUrlParams ["get"]: DELETE sends its fields in the body,
//     not in the URL (URLs end up in logs).
//   - responseHandling: besides 2xx, the short answers 409 (a job is still
//     running, a port was just taken), 422 (check failed), 403 (refused),
//     413 (upload too large), 429 (too many requests) and 507 (no space on
//     the NAS) are shown where the request came from. Other errors are not
//     swapped in.
const HtmxConfig string = `{"allowEval":false,"allowScriptTags":false,"includeIndicatorStyles":false,` +
	`"selfRequestsOnly":true,"historyCacheSize":0,"refreshOnHistoryMiss":true,` +
	`"withCredentials":false,"methodsThatUseUrlParams":["get"],` +
	`"responseHandling":[{"code":"204","swap":false},{"code":"[23]..","swap":true},` +
	`{"code":"^(409|422)$","swap":true},{"code":"^(403|413|429|507)$","swap":true,"error":true},` +
	`{"code":"[45]..","swap":false,"error":true},{"code":"...","swap":false}]}`
