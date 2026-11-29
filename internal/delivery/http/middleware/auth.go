package middleware

import (
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/jwt"
	"github.com/smart-parking/parking-backend/internal/pkg/response"
	"github.com/smart-parking/parking-backend/internal/repository"
)

// AuthMiddleware checks the Bearer token, then loads the user so that a
// blocked or deleted account, or a changed role, takes effect at once rather
// than when the 24h token expires.
func AuthMiddleware(secret string, users repository.UserRepository) fiber.Handler {
	return func(c *fiber.Ctx) error {
		authHeader := c.Get("Authorization")
		if authHeader == "" {
			return response.Error(c, fiber.StatusUnauthorized, "Avtorizatsiya talab qilinadi (Token yo'q)")
		}

		parts := strings.Split(authHeader, " ")
		if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
			return response.Error(c, fiber.StatusUnauthorized, "Token formati noto'g'ri (Bearer <token>)")
		}

		claims, err := jwt.ParseToken(parts[1], secret)
		if err != nil {
			return response.Error(c, fiber.StatusUnauthorized, "Yaroqsiz yoki muddati o'tgan token")
		}

		user, err := users.GetByID(claims.UserID)
		if err != nil || !user.Active {
			return response.Error(c, fiber.StatusUnauthorized, "Foydalanuvchi topilmadi yoki bloklangan")
		}

		c.Locals("user_id", user.ID)
		c.Locals("username", user.Username)
		c.Locals("role", user.Role)
		c.Locals("branch_id", user.BranchID)

		return c.Next()
	}
}

func RequireRole(allowedRoles ...domain.UserRole) fiber.Handler {
	return func(c *fiber.Ctx) error {
		roleVal := c.Locals("role")
		if roleVal == nil {
			return response.Error(c, fiber.StatusForbidden, "Ruxsat berilmagan")
		}

		userRole, ok := roleVal.(domain.UserRole)
		if !ok {
			return response.Error(c, fiber.StatusForbidden, "Ruxsat berilmagan")
		}

		for _, r := range allowedRoles {
			if userRole == r {
				return c.Next()
			}
		}

		return response.Error(c, fiber.StatusForbidden, "Ushbu amalni bajarish uchun huquqingiz yetarli emas")
	}
}

// RequireAdmin allows SUPERADMIN and ADMIN.
func RequireAdmin() fiber.Handler {
	return RequireRole(domain.RoleSuperAdmin, domain.RoleAdmin)
}
