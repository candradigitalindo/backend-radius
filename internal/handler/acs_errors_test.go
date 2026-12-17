package handler

import (
	"github.com/gofiber/fiber/v2"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestACSManualAutoMatchRequiresTenant(t *testing.T) {
	app := fiber.New()
	app.Post("/auto-match", NewGenieACSHandler(nil).AutoMatchONTs)
	response, err := app.Test(httptest.NewRequest(http.MethodPost, "/auto-match", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("missing tenant must never reach system auto-match: got %d", response.StatusCode)
	}
}
