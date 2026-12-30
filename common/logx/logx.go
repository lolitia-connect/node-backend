package logx

import (
	"io"
	"net/url"
	"os"
	"strings"

	log "github.com/sirupsen/logrus"
)

const (
	FieldComponent = "component"
	FieldNodeTag   = "node_tag"
	FieldTask      = "task"
)

type Config struct {
	Level  string
	Output string
}

type Handle struct {
	closer io.Closer
}

func Setup(cfg Config) (*Handle, error) {
	log.SetFormatter(&log.TextFormatter{
		FullTimestamp: true,
		DisableQuote:  true,
		PadLevelText:  false,
	})
	log.SetLevel(parseLevel(cfg.Level))

	if strings.TrimSpace(cfg.Output) == "" {
		log.SetOutput(os.Stdout)
		return &Handle{}, nil
	}

	f, err := os.OpenFile(cfg.Output, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		log.SetOutput(os.Stdout)
		return &Handle{}, err
	}
	log.SetOutput(f)
	return &Handle{closer: f}, nil
}

func (h *Handle) Close() error {
	if h == nil || h.closer == nil {
		return nil
	}
	err := h.closer.Close()
	h.closer = nil
	return err
}

func Component(name string) *log.Entry {
	return log.WithField(FieldComponent, name)
}

func Node(tag string) *log.Entry {
	return WithNodeTag(Component("node"), tag)
}

func Xray(tag string) *log.Entry {
	return WithNodeTag(Component("xray"), tag)
}

func Mieru(tag string) *log.Entry {
	return WithNodeTag(Component("mieru"), tag)
}

func Task(name string) *log.Entry {
	return Component("task").WithField(FieldTask, name)
}

func WithNodeTag(entry *log.Entry, tag string) *log.Entry {
	if entry == nil {
		entry = Component("node")
	}
	return entry.WithField(FieldNodeTag, SafeNodeTag(tag))
}

// SafeNodeTag removes credentials and query data from a controller's panel URL without changing its routing tag.
func SafeNodeTag(tag string) string {
	end := strings.LastIndex(tag, "]-")
	if !strings.HasPrefix(tag, "[") || end < 0 {
		return tag
	}
	rawURL := tag[1:end]
	if !strings.ContainsAny(rawURL, "@?#") {
		return tag
	}
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint.Host == "" {
		return "[invalid panel url" + tag[end:]
	}
	endpoint.User = nil
	endpoint.RawQuery, endpoint.Fragment, endpoint.RawFragment = "", "", ""
	endpoint.ForceQuery = false
	return "[" + endpoint.String() + tag[end:]
}

type redactedError struct {
	message string
	cause   error
}

func (e redactedError) Error() string { return e.message }
func (e redactedError) Unwrap() error { return e.cause }

// RedactError preserves error identity without printing a potentially sensitive cause.
func RedactError(message string, cause error) error {
	return redactedError{message: message, cause: cause}
}

func parseLevel(level string) log.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return log.DebugLevel
	case "warn", "warning":
		return log.WarnLevel
	case "error":
		return log.ErrorLevel
	case "info", "":
		return log.InfoLevel
	default:
		return log.InfoLevel
	}
}
