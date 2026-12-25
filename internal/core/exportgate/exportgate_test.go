// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package exportgate

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

// One owner cannot take every slot, the process has a ceiling of its
// own, and giving one slot back twice frees one.
func TestTheGateBoundsAnOwnerAndTheProcess(t *testing.T) {
	var g Gate

	releases := []func(){}
	for range MaxPerOwner {
		release, err := g.Enter("a")
		if err != nil {
			t.Fatalf("Enter: %v", err)
		}

		releases = append(releases, release)
	}

	if _, err := g.Enter("a"); !errors.Is(err, ErrOwnerBusy) {
		t.Fatalf("one export too many for an owner answered %v", err)
	}

	for i := range MaxPerProcess - MaxPerOwner {
		if _, err := g.Enter(fmt.Sprintf("other-%d", i)); err != nil {
			t.Fatalf("Enter: %v", err)
		}
	}

	if _, err := g.Enter("late"); !errors.Is(err, ErrProcessBusy) {
		t.Fatalf("one export too many for the process answered %v", err)
	}

	releases[0]()
	releases[0]()
	if _, err := g.Enter("late"); err != nil {
		t.Fatalf("a freed slot was refused: %v", err)
	}

	if _, err := g.Enter("later"); !errors.Is(err, ErrProcessBusy) {
		t.Fatalf("one release freed two slots: %v", err)
	}
}

// The slot of a finished answer is held until the answer is written.
func TestTheSlotIsHeldUntilTheAnswerIsWritten(t *testing.T) {
	var g Gate
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		release, err := g.Enter("a")
		if err != nil {
			return Refuse(c, err)
		}

		err = SendJSON(c, fiber.Map{"a": 1}, release)
		if g.running != 1 {
			t.Errorf("%d slots held before the answer was written, want 1", g.running)
		}

		return err
	})

	for range MaxPerProcess + 1 {
		resp, err := app.Test(httptest.NewRequest("GET", "/", nil))
		if err != nil {
			t.Fatal(err)
		}

		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status %d, a slot was not given back", resp.StatusCode)
		}

		_ = resp.Body.Close()
	}
}
