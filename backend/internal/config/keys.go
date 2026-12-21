package config

// Names of every setting. All of them live in the .env file; an environment
// variable with the same name overrides the file.
const (
	KeyBaseURL            string = "AUTOHOSTER_BASE_URL"
	KeyListenAddr         string = "AUTOHOSTER_LISTEN_ADDR"
	KeyWebhookListenAddr  string = "AUTOHOSTER_WEBHOOK_LISTEN_ADDR"
	KeyTrustedProxies     string = "AUTOHOSTER_TRUSTED_PROXIES"
	KeyDBHost             string = "AUTOHOSTER_DB_HOST"
	KeyDBPort             string = "AUTOHOSTER_DB_PORT"
	KeyDBName             string = "AUTOHOSTER_DB_NAME"
	KeyDBUser             string = "AUTOHOSTER_DB_USER"
	KeyDBPassword         string = "AUTOHOSTER_DB_PASSWORD" // #nosec G101 -- the setting's name, not a password
	KeyDBMigrateUser      string = "AUTOHOSTER_DB_MIGRATE_USER"
	KeyDBMigratePassword  string = "AUTOHOSTER_DB_MIGRATE_PASSWORD" // #nosec G101 -- the setting's name, not a password
	KeyDBTLS              string = "AUTOHOSTER_DB_TLS"
	KeyDBTLSCAFile        string = "AUTOHOSTER_DB_TLS_CA_FILE"
	KeyMasterKey          string = "AUTOHOSTER_MASTER_KEY"
	KeySitesRoot          string = "AUTOHOSTER_SITES_ROOT"
	KeyDataRoot           string = "AUTOHOSTER_DATA_ROOT"
	KeyDockerHost         string = "AUTOHOSTER_DOCKER_HOST"
	KeyBackupDir          string = "AUTOHOSTER_BACKUP_DIR"
	KeyBackupAgeRecipient string = "AUTOHOSTER_BACKUP_AGE_RECIPIENT"
	KeyLogLevel           string = "AUTOHOSTER_LOG_LEVEL"
	KeyLogFormat          string = "AUTOHOSTER_LOG_FORMAT"
	// KeyDevMySQLRootPassword is read only by deploy/dev/compose.yaml.
	KeyDevMySQLRootPassword string = "AUTOHOSTER_DEV_MYSQL_ROOT_PASSWORD" // #nosec G101 -- the setting's name, not a password
)

// keyPrefix starts every AutoHoster setting.
const keyPrefix string = "AUTOHOSTER_"

// keySpec describes one setting.
type keySpec struct {
	name         string
	defaultValue string
	secret       bool
}

// allKeys lists every known setting, in the order of .env.example.
var allKeys []keySpec = []keySpec{
	{name: KeyBaseURL},
	{name: KeyListenAddr, defaultValue: "127.0.0.1:8080"},
	{name: KeyWebhookListenAddr},
	{name: KeyTrustedProxies},
	{name: KeyDBHost, defaultValue: "127.0.0.1"},
	{name: KeyDBPort, defaultValue: "3306"},
	{name: KeyDBName, defaultValue: "autohoster"},
	{name: KeyDBUser, defaultValue: "autohoster"},
	{name: KeyDBPassword, secret: true},
	{name: KeyDBMigrateUser, defaultValue: "autohoster_migrate"},
	{name: KeyDBMigratePassword, secret: true},
	{name: KeyDBTLS, defaultValue: string(TLSVerify)},
	{name: KeyDBTLSCAFile},
	{name: KeyMasterKey, secret: true},
	{name: KeySitesRoot},
	{name: KeyDataRoot, defaultValue: "/var/lib/autohoster/data"},
	{name: KeyDockerHost, defaultValue: "tcp://127.0.0.1:2375"},
	{name: KeyBackupDir},
	{name: KeyBackupAgeRecipient},
	{name: KeyLogLevel, defaultValue: "info"},
	{name: KeyLogFormat, defaultValue: "text"},
	{name: KeyDevMySQLRootPassword, secret: true},
}

// commandKeys lists the settings each command uses (shown in its summary).
var commandKeys map[Command][]string = map[Command][]string{
	CommandServe: {
		KeyBaseURL, KeyListenAddr, KeyWebhookListenAddr, KeyTrustedProxies,
		KeyDBHost, KeyDBPort, KeyDBName, KeyDBUser, KeyDBPassword, KeyDBTLS, KeyDBTLSCAFile,
		KeyMasterKey, KeySitesRoot, KeyLogLevel, KeyLogFormat,
	},
	CommandExecutor: {
		KeyDBHost, KeyDBPort, KeyDBName, KeyDBUser, KeyDBPassword, KeyDBTLS, KeyDBTLSCAFile,
		KeyMasterKey, KeySitesRoot, KeyDataRoot, KeyDockerHost, KeyLogLevel, KeyLogFormat,
	},
	CommandMigrate: {
		KeyDBHost, KeyDBPort, KeyDBName, KeyDBUser, KeyDBMigrateUser, KeyDBMigratePassword, KeyDBTLS, KeyDBTLSCAFile,
		KeyLogLevel, KeyLogFormat,
	},
	CommandAccountsSQL: {
		KeyDBName, KeyDBUser, KeyDBPassword, KeyDBMigrateUser, KeyDBMigratePassword, KeyDBTLS,
		KeyLogLevel, KeyLogFormat,
	},
	CommandInviteCreate: {
		KeyBaseURL, KeyDBHost, KeyDBPort, KeyDBName, KeyDBUser, KeyDBPassword, KeyDBTLS, KeyDBTLSCAFile,
		KeyLogLevel, KeyLogFormat,
	},
	CommandResetCreate: {
		KeyBaseURL, KeyDBHost, KeyDBPort, KeyDBName, KeyDBUser, KeyDBPassword, KeyDBTLS, KeyDBTLSCAFile,
		KeyLogLevel, KeyLogFormat,
	},
	CommandBackup: {
		KeyDBHost, KeyDBPort, KeyDBName, KeyDBUser, KeyDBPassword, KeyDBTLS, KeyDBTLSCAFile,
		KeyDataRoot, KeyBackupDir, KeyBackupAgeRecipient, KeyLogLevel, KeyLogFormat,
	},
}

// findKey returns the spec for a setting name.
func findKey(name string) (keySpec, bool) {
	for _, spec := range allKeys {
		if spec.name == name {
			return spec, true
		}
	}
	return keySpec{}, false
}

// SecretKeyNames returns the names of all settings that hold secrets.
func SecretKeyNames() []string {
	var names []string
	for _, spec := range allKeys {
		if spec.secret {
			names = append(names, spec.name)
		}
	}
	return names
}
