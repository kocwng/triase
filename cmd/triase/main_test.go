package main

import "testing"

func TestWebhookSecretsFromEnv(t *testing.T) {
	got := webhookSecrets([]string{
		"WEBHOOK_SECRET_QONTAK=0123456789abcdef",
		"WEBHOOK_SECRET_MY_DESK=fedcba9876543210",
		"WEBHOOK_SECRET_EMPTY=",
		"PATH=/usr/bin",
	})
	if len(got) != 2 || string(got["qontak"]) != "0123456789abcdef" || string(got["my-desk"]) != "fedcba9876543210" {
		t.Fatalf("got %v", got)
	}
}
