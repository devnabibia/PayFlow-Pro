package main

import (
	"fmt"
	"net"
	"strings"
)

// portOf returns the port from a listen address like ":8080" or "0.0.0.0:8080".
func portOf(addr string) string {
	if _, p, err := net.SplitHostPort(addr); err == nil && p != "" {
		return p
	}
	return strings.TrimPrefix(addr, ":")
}

// banner is the "what now?" text printed once the server is actually listening.
// goos selects shell-appropriate examples: PowerShell cannot run the bash/curl lines
// (its `curl` is an alias for Invoke-WebRequest, and its quoting differs).
func banner(goos, addr, adminToken string, simulated bool) string {
	port := portOf(addr)
	base := "http://localhost:" + port
	var b strings.Builder
	fmt.Fprintf(&b, "\nPayFlow is up on %s (providers simulated: %v)\n", base, simulated)
	if goos == "windows" {
		fmt.Fprintf(&b, "  health:       Invoke-RestMethod %s/readyz\n", base)
		fmt.Fprintf(&b, "  new merchant: Invoke-RestMethod -Method Post -Uri %s/admin/merchants `\n", base)
		fmt.Fprintf(&b, "                  -Headers @{Authorization='Bearer %s'} `\n", adminToken)
		fmt.Fprintf(&b, "                  -Body '{\"id\":\"shop\",\"name\":\"My Shop\"}'\n")
		fmt.Fprintf(&b, "  walkthrough:  .\\scripts\\demo.ps1\n\n")
		return b.String()
	}
	fmt.Fprintf(&b, "  health:       curl %s/readyz\n", base)
	fmt.Fprintf(&b, "  new merchant: curl -X POST %s/admin/merchants -H 'Authorization: Bearer %s' -d '{\"id\":\"shop\",\"name\":\"My Shop\"}'\n", base, adminToken)
	fmt.Fprintf(&b, "  walkthrough:  ./scripts/demo.sh\n\n")
	return b.String()
}

// portInUseHelp explains the most common reason PayFlow cannot start.
func portInUseHelp(goos, addr string, err error) error {
	port := portOf(addr)
	var other string
	if goos == "windows" {
		other = "  use another port:  $env:HTTP_ADDR=\":8081\"; go run .\n" +
			"  see what holds it: Get-NetTCPConnection -LocalPort " + port + " | Select OwningProcess\n" +
			"  stop an earlier PayFlow started with Docker:  docker compose down"
	} else {
		other = "  use another port:  HTTP_ADDR=:8081 go run .\n" +
			"  see what holds it: lsof -i :" + port + "\n" +
			"  stop an earlier PayFlow started with Docker:  docker compose down"
	}
	return fmt.Errorf("cannot listen on %s: %w\n\nAnother program is already using port %s. That is often an earlier\n"+
		"PayFlow (for example the Docker stack, which is then already running for you).\n%s", addr, err, port, other)
}
