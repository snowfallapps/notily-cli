package main

import (
	"flag"
	"slices"
	"testing"
)

func TestSendArgumentsKeepPositionalsWithMixedTargets(t *testing.T) {
	flags := flag.NewFlagSet("send", flag.ContinueOnError)
	jsonOutput := flags.Bool("json", false, "print JSON")
	var targets targetFlags
	targets.register(flags)
	options, positional := splitSendArguments(flags, []string{
		"--json", "Build complete", "--to", "Phone,Build server", "Version 1.2 is ready",
		"--topic", "deployments", "--to", "Tablet", "--topic=alerts",
	})
	if err := parseFlags(flags, options); err != nil {
		t.Fatal(err)
	}
	if !*jsonOutput || !slices.Equal(positional, []string{"Build complete", "Version 1.2 is ready"}) {
		t.Fatalf("unexpected output flag or positionals: %v, %q", *jsonOutput, positional)
	}
	if !slices.Equal(targets.to, []string{"Phone", "Build server", "Tablet"}) ||
		!slices.Equal(targets.topics, []string{"deployments", "alerts"}) {
		t.Fatalf("unexpected targets: %+v", targets)
	}
}
