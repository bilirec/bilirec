package rest

import "github.com/gofiber/fiber/v3"

const swaggerSpecCacheControl = "public, max-age=3600"

// registerSwaggerSpec serves the OpenAPI spec only. Production builds do not
// bundle Swagger UI; the spec is meant for external tools (Postman, Apifox, IDE).
func registerSwaggerSpec(app *fiber.App, specPath string) {
	app.Get(swaggerSpecURL(), func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)
		c.Set(fiber.HeaderCacheControl, swaggerSpecCacheControl)
		return c.SendFile(specPath)
	})
}

// swaggerSpecURL is the public spec path, decoupled from the filesystem
// location. contrib/swagger derived it with path.Join("/", FilePath); a fixed
// string also avoids its broken link on Windows absolute paths.
func swaggerSpecURL() string {
	return "/docs/swagger.json"
}
