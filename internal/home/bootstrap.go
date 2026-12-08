package home

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"ouroboros/internal/config"
	"ouroboros/internal/credentials"
	"ouroboros/internal/identity"
	"ouroboros/internal/openai"
	"ouroboros/internal/web"
)

// Environment variables used for headless first-start bootstrapping.
const (
	NameEnv            = "OURO_NAME"
	ModelEnv           = "OURO_MODEL"
	WebEnabledEnv      = "OURO_WEB_ENABLED"
	WebPortEnv         = "OURO_WEB_PORT"
	WebUserEnv         = "OURO_WEB_USER"
	WebPasswordEnv     = "OURO_WEB_PASSWORD"
	WebPasswordHashEnv = "OURO_WEB_PASSWORD_HASH"
	WebPasswordFileEnv = "OURO_WEB_PASSWORD_FILE"
)

// deepSeekProvider and deepSeekBaseURL configure an initial DeepSeek access
// when DEEPSEEK_API_KEY is supplied during headless bootstrap.
const (
	deepSeekProvider = "deepseek"
	deepSeekBaseURL  = "https://api.deepseek.com"
)

// BootstrapOptions holds the environment inputs for headless node setup.
type BootstrapOptions struct {
	Name            string
	Model           string
	WebEnabled      string
	WebPort         string
	WebUser         string
	WebPassword     string
	WebPasswordHash string
	WebPasswordFile string
	OpenAIBaseURL   string
	OpenAIAPIKey    string
	DeepSeekAPIKey  string
	// Hostname returns a fallback node name when Name is empty; nil uses
	// os.Hostname.
	Hostname func() (string, error)
}

// BootstrapOptionsFromEnv reads the headless bootstrap variables from the
// process environment.
func BootstrapOptionsFromEnv() BootstrapOptions {
	return BootstrapOptions{
		Name:            os.Getenv(NameEnv),
		Model:           os.Getenv(ModelEnv),
		WebEnabled:      os.Getenv(WebEnabledEnv),
		WebPort:         os.Getenv(WebPortEnv),
		WebUser:         os.Getenv(WebUserEnv),
		WebPassword:     os.Getenv(WebPasswordEnv),
		WebPasswordHash: os.Getenv(WebPasswordHashEnv),
		WebPasswordFile: os.Getenv(WebPasswordFileEnv),
		OpenAIBaseURL:   os.Getenv("OPENAI_BASE_URL"),
		OpenAIAPIKey:    os.Getenv("OPENAI_API_KEY"),
		DeepSeekAPIKey:  os.Getenv("DEEPSEEK_API_KEY"),
	}
}

// Active reports whether any headless bootstrap variable is set. Provider keys
// alone do not trigger headless bootstrap so interactive CLI setup continues to
// offer them on a desktop terminal.
func (o BootstrapOptions) Active() bool {
	return o.Name != "" || o.Model != "" || o.WebEnabled != "" || o.WebPort != "" ||
		o.WebUser != "" || o.WebPassword != "" || o.WebPasswordHash != "" || o.WebPasswordFile != ""
}

func (o BootstrapOptions) defaultName() string {
	host := os.Hostname
	if o.Hostname != nil {
		host = o.Hostname
	}
	if name, err := host(); err == nil && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return "ouroboros"
}

// BootstrapFromEnv runs headless first-start configuration from the process
// environment when config.json in d is missing or not yet servable.
func (d Dir) BootstrapFromEnv() (bool, error) {
	return d.Bootstrap(BootstrapOptionsFromEnv())
}

// Bootstrap initializes missing or incomplete node configuration in d without a
// terminal, preserving an already servable configuration and any stored
// password hash across restarts. It reports whether config.json was written.
func (d Dir) Bootstrap(o BootstrapOptions) (bool, error) {
	if !o.Active() {
		return false, nil
	}
	root := d.Root()
	var changed bool
	err := config.Update(string(root), func(c *config.Config) error {
		_, statErr := os.Stat(root.path("config.json"))
		fresh := errors.Is(statErr, os.ErrNotExist)
		if !fresh && c.Servable() {
			return nil
		}
		if err := applyBootstrapName(c, o); err != nil {
			return err
		}
		if err := applyBootstrapWeb(c, o); err != nil {
			return err
		}
		if err := root.applyBootstrapLLM(c, o); err != nil {
			return err
		}
		if fresh && c.Plugins == nil {
			c.Plugins = &config.Plugins{Off: config.HeadlessPluginsOff()}
		}
		if c.Tools == nil {
			c.Tools = config.DefaultTools()
		}
		if c.PrivateKey == "" {
			c.PrivateKey = identity.Generate().Private()
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}

func applyBootstrapName(c *config.Config, o BootstrapOptions) error {
	if c.Name != "" {
		return nil
	}
	name := strings.TrimSpace(o.Name)
	if name == "" {
		name = o.defaultName()
	}
	if err := config.ValidName(config.FieldName, name); err != nil {
		return fmt.Errorf("%s: %w", NameEnv, err)
	}
	c.Name = name
	return nil
}

func applyBootstrapWeb(c *config.Config, o BootstrapOptions) error {
	webTouched := o.WebEnabled != "" || o.WebPort != "" || o.WebUser != "" ||
		o.WebPassword != "" || o.WebPasswordHash != "" || o.WebPasswordFile != ""
	if o.WebEnabled != "" {
		enabled, err := strconv.ParseBool(strings.TrimSpace(o.WebEnabled))
		if err != nil {
			return fmt.Errorf("%s: %q is not true or false", WebEnabledEnv, o.WebEnabled)
		}
		c.Web.Enabled = enabled
	}
	if o.WebPort != "" {
		port, err := strconv.Atoi(strings.TrimSpace(o.WebPort))
		if err != nil {
			return fmt.Errorf("%s: %q is not a port number", WebPortEnv, o.WebPort)
		}
		if err := config.ValidWebPort(port); err != nil {
			return fmt.Errorf("%s: %w", WebPortEnv, err)
		}
		if c.Web.Port == 0 {
			c.Web.Port = port
		}
	} else if webTouched && c.Web.Port == 0 {
		c.Web.Port = config.DefaultWebPort
	}
	if c.Web.User == "" && o.WebUser != "" {
		user := strings.TrimSpace(o.WebUser)
		if err := config.ValidWebUser(user); err != nil {
			return fmt.Errorf("%s: %w", WebUserEnv, err)
		}
		c.Web.User = user
	}
	if c.Web.Password == "" {
		hash, err := resolveBootstrapPassword(o)
		if err != nil {
			return err
		}
		c.Web.Password = hash
	}
	if c.Web.Enabled || c.Web.Password != "" {
		if err := config.ValidWebUser(c.Web.User); err != nil {
			return fmt.Errorf("%s is required when configuring web authentication: %w", WebUserEnv, err)
		}
	}
	if c.Web.Enabled {
		if c.Web.Password == "" {
			return fmt.Errorf("web UI requires a password: set %s, %s or %s", WebPasswordEnv, WebPasswordFileEnv, WebPasswordHashEnv)
		}
		if err := web.ValidHash(c.Web.Password); err != nil {
			return fmt.Errorf("web.password: %w", err)
		}
	}
	return nil
}

func resolveBootstrapPassword(o BootstrapOptions) (string, error) {
	sources := 0
	if o.WebPassword != "" {
		sources++
	}
	if o.WebPasswordFile != "" {
		sources++
	}
	if o.WebPasswordHash != "" {
		sources++
	}
	if sources > 1 {
		return "", fmt.Errorf("set only one of %s, %s or %s", WebPasswordEnv, WebPasswordFileEnv, WebPasswordHashEnv)
	}
	if o.WebPasswordHash != "" {
		hash := strings.TrimSpace(o.WebPasswordHash)
		if err := web.ValidHash(hash); err != nil {
			return "", fmt.Errorf("%s: %w", WebPasswordHashEnv, err)
		}
		return hash, nil
	}
	if o.WebPasswordFile != "" {
		raw, err := os.ReadFile(o.WebPasswordFile)
		if err != nil {
			return "", fmt.Errorf("%s: %w", WebPasswordFileEnv, err)
		}
		hash, err := web.Hash(strings.TrimRight(string(raw), "\r\n"))
		if err != nil {
			return "", fmt.Errorf("%s: %w", WebPasswordFileEnv, err)
		}
		return hash, nil
	}
	if o.WebPassword != "" {
		hash, err := web.Hash(o.WebPassword)
		if err != nil {
			return "", fmt.Errorf("%s: %w", WebPasswordEnv, err)
		}
		return hash, nil
	}
	return "", nil
}

func (d Dir) applyBootstrapLLM(c *config.Config, o BootstrapOptions) error {
	if c.Access != "" {
		return nil
	}
	existing, err := d.Credentials().List()
	if err != nil {
		return err
	}
	var firstAccess string
	if len(existing) > 0 {
		firstAccess = existing[0].ID
	} else {
		if strings.TrimSpace(o.OpenAIBaseURL) != "" || strings.TrimSpace(o.OpenAIAPIKey) != "" {
			endpoint := strings.TrimRight(strings.TrimSpace(cmp.Or(o.OpenAIBaseURL, openai.DefaultBaseURL)), "/")
			saved, err := d.Credentials().Put(credentials.Access{
				Provider:    openai.ProviderName,
				Credentials: openai.Credentials(endpoint, strings.TrimSpace(o.OpenAIAPIKey)),
			})
			if err != nil {
				return err
			}
			firstAccess = saved.ID
		}
		if key := strings.TrimSpace(o.DeepSeekAPIKey); key != "" {
			creds := openai.Credentials(deepSeekBaseURL, key)
			creds.Title = "DeepSeek"
			saved, err := d.Credentials().Put(credentials.Access{
				Provider:    deepSeekProvider,
				Credentials: creds,
			})
			if err != nil {
				return err
			}
			if firstAccess == "" {
				firstAccess = saved.ID
			}
		}
	}
	if o.Model == "" {
		return nil
	}
	model := strings.TrimSpace(o.Model)
	if err := config.ValidName(config.FieldModel, model); err != nil {
		return fmt.Errorf("%s: %w", ModelEnv, err)
	}
	if firstAccess == "" {
		return fmt.Errorf("%s requires an initial provider endpoint or API key", ModelEnv)
	}
	c.Access, c.Model = firstAccess, model
	return nil
}
