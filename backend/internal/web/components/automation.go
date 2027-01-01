package components

// AutomationView is a site's "Automatic deploys" page.
type AutomationView struct {
	SiteID  uint64
	Name    string
	HasRepo bool
	// Enabled and Polls say what is switched on (the Edit page changes it).
	Enabled   bool
	Polls     bool
	Stopped   bool
	Summary   string
	LastPoll  string
	PollError string
	// WebhooksOn is false when this server has no webhook listener.
	WebhooksOn   bool
	BaseURLSet   bool
	HasWebhook   bool
	WebhookURL   string
	LastDelivery string
	// NewSecret is the webhook secret just made, shown this once.
	NewSecret string
	PublicKey string
	UsesSSH   bool
	// NewKey is set when the deploy key was just replaced.
	NewKey bool
}

// EnvView is a site's "Environment variables" page. It never has values.
type EnvView struct {
	SiteID  uint64
	Name    string
	Names   []string
	Status  SiteStatusView
	Notice  string
	Error   string
	NewName string
}

// pollChoices are the poll intervals of the form, in seconds.
var pollChoices []string = []string{"60", "300", "900", "3600", "0"}

// pollLabels name the poll intervals.
var pollLabels map[string]string = map[string]string{
	"60": "every minute", "300": "every 5 minutes", "900": "every 15 minutes", "3600": "every hour",
	"0": "never — webhook only",
}

// PollLabel names a poll interval in seconds.
func PollLabel(seconds string) string {
	var label string
	var ok bool
	label, ok = pollLabels[seconds]
	if !ok {
		return "every " + seconds + " seconds"
	}
	return label
}

// pollOptions are the choices, with the current one even if it was set by
// hand in MySQL.
func pollOptions(current string) []string {
	var ok bool
	_, ok = pollLabels[current]
	if ok || current == "" {
		return pollChoices
	}
	return append([]string{current}, pollChoices...)
}
