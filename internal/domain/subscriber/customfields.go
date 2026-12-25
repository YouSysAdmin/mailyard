// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package subscriber

import (
	"fmt"
	"reflect"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/database"
)

// What one subscriber's custom fields may hold. The bytes are the ones
// stored: a page of subscribers is decoded whole, and nested JSON takes
// many times its stored size in memory.
const (
	maxCustomFields     = 50
	maxCustomFieldBytes = 16 << 10
)

// CustomFieldsRefusal is the reason next cannot be stored over stored,
// or empty. The one bound for every route that writes custom fields,
// asked about the RESULT of a merge and not only about what was sent.
//
// Fields written back unchanged always pass, so a row stored before
// there was a bound can still have its name corrected.
func CustomFieldsRefusal(stored, next map[string]any) string {
	if len(next) > maxCustomFields && !reflect.DeepEqual(stored, next) {
		return fmt.Sprintf("Custom fields must be at most %d items", maxCustomFields)
	}

	if len(database.MustJSON(next)) > maxCustomFieldBytes && !reflect.DeepEqual(stored, next) {
		return fmt.Sprintf("Custom fields must be at most %d KiB of JSON", maxCustomFieldBytes>>10)
	}

	return ""
}

// RefuseCustomFields answers a CustomFieldsRefusal with a 400 naming the
// field.
func RefuseCustomFields(c fiber.Ctx, reason string) error {
	return response.BadRequestFields(c, reason, []validation.FieldError{
		{Field: "custom_fields", Rule: "max", Message: reason},
	})
}
