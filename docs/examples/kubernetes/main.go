package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

func main() {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	caPEM, err := os.ReadFile(os.Getenv("GBX_CA_FILE"))
	if err != nil {
		log.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		log.Fatal("GBX_CA_FILE contains no certificate")
	}
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}

	client, err := gearbox.New(
		os.Getenv("GBX_URL"),
		gearbox.TokenFile(os.Getenv("GBX_TOKEN_FILE")),
		gearbox.WithTransport(transport),
	)
	if err != nil {
		log.Fatal(err)
	}

	idempotencyKey := strings.TrimSpace(os.Getenv("GBX_IDEMPOTENCY_KEY"))
	if idempotencyKey == "" {
		idempotencyKey, err = gearbox.NewIdempotencyKey()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Fprintf(os.Stderr, "Idempotency-Key: %s\n", idempotencyKey)
	}

	text := "Reply with one short sentence."
	request := &gearbox.CallRequest{
		Model: gearbox.Alias(os.Getenv("GBX_ALIAS")),
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	}

	result, err := client.Run(context.Background(), request, gearbox.WithIdempotencyKey(idempotencyKey))
	if err != nil {
		var problem *gearbox.Error
		if errors.As(err, &problem) {
			fmt.Fprintf(os.Stderr, "%s (%d): %s\n", problem.ProblemType(), problem.Status, problem.Detail)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}

	if result.Call.State != gearbox.CallStateSucceeded {
		if result.Call.Error != nil {
			fmt.Fprintf(os.Stderr, "%s: %s\n", result.Call.Error.Type, result.Call.Error.Title)
		} else {
			fmt.Fprintf(os.Stderr, "call ended %s\n", result.Call.State)
		}
		os.Exit(1)
	}
	if result.Call.Content != nil {
		for _, block := range *result.Call.Content {
			if block.Type == gearbox.ResponseBlockTypeText && block.Text != nil {
				fmt.Println(*block.Text)
			}
		}
	}
	fmt.Printf("charge: %d micro-USD\n", result.Call.Charge)
}
