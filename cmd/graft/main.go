package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
)

const usage = `Usage: graft COMMAND [NAME] --namespace NAMESPACE [options]

  create NAME --template TEMPLATE [--ttl 2h] [--request-id ID]
  wait NAME [--uid UID] [--request-id ID]
  status NAME [--uid UID] [--request-id ID]
  list
  delete NAME --uid UID [--request-id ID]

Options: --output text|json  --timeout 90s  --kubeconfig FILE  --context CONTEXT
`

type options struct {
	command, name, namespace         string
	kubeconfig, kubeContext          string
	output, template, uid, requestID string
	ttl, timeout                     time.Duration
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9./:_-]{0,252}$`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "graft:", err)
		fmt.Fprint(stderr, usage)
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	c, err := o.client()
	if err != nil {
		fmt.Fprintln(stderr, "graft: check your kubeconfig and context")
		return 1
	}
	results, err := o.execute(ctx, c)
	if err != nil {
		code, message := failure(ctx, err)
		fmt.Fprintln(stderr, "graft:", message)
		return code
	}
	if err := o.write(stdout, results); err != nil {
		fmt.Fprintln(stderr, "graft: cannot write output")
		return 1
	}
	return 0
}

func parse(args []string) (options, error) {
	var o options
	if len(args) == 0 {
		return o, errors.New("a command is required")
	}
	o.command, args = args[0], args[1:]
	f := flag.NewFlagSet(o.command, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.namespace, "namespace", "", "preview namespace")
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file")
	f.StringVar(&o.kubeContext, "context", "", "kubeconfig context")
	f.StringVar(&o.output, "output", "text", "text or json")
	f.DurationVar(&o.timeout, "timeout", 90*time.Second, "command deadline")
	switch o.command {
	case "help", "-h", "--help":
		return o, flag.ErrHelp
	case "create":
		f.StringVar(&o.template, "template", "", "approved template")
		f.DurationVar(&o.ttl, "ttl", 2*time.Hour, "time to live")
	case "status", "wait", "delete":
		f.StringVar(&o.uid, "uid", "", "expected branch UID")
	case "list":
	default:
		return o, errors.New("unknown command")
	}
	if o.command != "list" {
		f.StringVar(&o.requestID, "request-id", "", "request identifier")
		if len(args) > 0 && len(validation.IsDNS1123Subdomain(args[0])) == 0 {
			o.name, args = args[0], args[1:]
		}
	}
	if err := parseFlags(f, args); err != nil {
		return o, err
	}
	return o, o.validate()
}

func parseFlags(f *flag.FlagSet, args []string) error {
	err := f.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil || f.NArg() != 0 {
		return errors.New("invalid arguments")
	}
	f.Visit(func(option *flag.Flag) {
		if option.Value.String() == "" {
			err = errors.New("--" + option.Name + " must not be empty")
		}
	})
	return err
}

func (o options) validate() error {
	if o.command != "list" && o.name == "" {
		return errors.New("provide a valid branch name before the flags")
	}
	if len(validation.IsDNS1123Label(o.namespace)) != 0 {
		return errors.New("provide a valid --namespace")
	}
	if o.timeout <= 0 || (o.output != "text" && o.output != "json") {
		return errors.New("expected a positive --timeout and --output text or json")
	}
	return o.validateBranch()
}

func (o options) validateBranch() error {
	if o.command == "create" && (len(validation.IsDNS1123Subdomain(o.template)) != 0 || o.ttl < 10*time.Second || o.ttl > 24*time.Hour) {
		return errors.New("provide a valid --template and a --ttl between 10s and 24h")
	}
	if o.command == "delete" && o.uid == "" {
		return errors.New("delete requires --uid from create or status")
	}
	if (o.requestID != "" && !identifier.MatchString(o.requestID)) || (o.uid != "" && !identifier.MatchString(o.uid)) {
		return errors.New("invalid --request-id or --uid")
	}
	return nil
}

func failure(ctx context.Context, err error) (int, string) {
	// HTTP can report a signal-specific cause or a transport failure during cancellation.
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	switch {
	case errors.Is(err, context.Canceled):
		return 130, "canceled"
	case errors.Is(err, context.DeadlineExceeded), apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return 6, "request timed out"
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return 5, "request denied, check permissions and quota"
	case errors.Is(err, errConflict), apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
		return 4, "branch identity or specification changed, or deletion is in progress"
	case apierrors.IsNotFound(err):
		return 3, "resource not found"
	case apierrors.IsInvalid(err):
		return 1, "request rejected by validation"
	case errors.Is(err, errFailed):
		return 1, "branch provisioning failed, inspect its Ready condition"
	default:
		return 1, "Kubernetes request failed"
	}
}
