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
const HtmxConfig string = `{"allowEval":false,"allowScriptTags":false,"includeIndicatorStyles":false,` +
	`"selfRequestsOnly":true,"historyCacheSize":0,"refreshOnHistoryMiss":true,` +
	`"withCredentials":false,"methodsThatUseUrlParams":["get"]}`
