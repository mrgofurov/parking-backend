package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
)

type fakeUsers struct{ m map[uuid.UUID]*domain.User }

func (f *fakeUsers) GetByID(id uuid.UUID) (*domain.User, error) {
	if u, ok := f.m[id]; ok {
		c := *u
		return &c, nil
	}
	return nil, errors.New("not found")
}
func (f *fakeUsers) GetByUsername(name string) (*domain.User, error) {
	for _, u := range f.m {
		if u.Username == name {
			c := *u
			return &c, nil
		}
	}
	return nil, errors.New("not found")
}
func (f *fakeUsers) List() ([]domain.User, error) { return nil, nil }
func (f *fakeUsers) Create(u *domain.User) error  { f.m[u.ID] = u; return nil }
func (f *fakeUsers) Update(u *domain.User) error  { f.m[u.ID] = u; return nil }
func (f *fakeUsers) Delete(id uuid.UUID) error    { delete(f.m, id); return nil }

func newRoleApp(repo *fakeUsers, actor *domain.User) *fiber.App {
	h := NewAuthHandler(repo, &config.Config{})
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error {
		c.Locals("user_id", actor.ID)
		c.Locals("role", actor.Role)
		return c.Next()
	})
	app.Post("/users", h.CreateUser)
	app.Put("/users/:id", h.UpdateUser)
	app.Delete("/users/:id", h.DeleteUser)
	return app
}

func do(t *testing.T, app *fiber.App, method, path string, body any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode
}

func TestUserRoleRules(t *testing.T) {
	mk := func(name string, role domain.UserRole) *domain.User {
		return &domain.User{ID: uuid.New(), Username: name, Role: role, Active: true}
	}
	super, admin, admin2, op := mk("root", domain.RoleSuperAdmin), mk("adm", domain.RoleAdmin),
		mk("adm2", domain.RoleAdmin), mk("op", domain.RoleOperator)
	repo := func() *fakeUsers {
		m := map[uuid.UUID]*domain.User{}
		for _, u := range []*domain.User{super, admin, admin2, op} {
			c := *u
			m[u.ID] = &c
		}
		return &fakeUsers{m: m}
	}
	newUser := func(role domain.UserRole) map[string]any {
		return map[string]any{"username": "new" + string(role), "password": "secret1", "role": role}
	}
	path := func(u *domain.User) string { return "/users/" + u.ID.String() }

	cases := []struct {
		name   string
		actor  *domain.User
		method string
		path   string
		body   any
		want   int
	}{
		{"super creates admin", super, "POST", "/users", newUser(domain.RoleAdmin), 201},
		{"super creates operator", super, "POST", "/users", newUser(domain.RoleOperator), 201},
		{"super cannot create superadmin", super, "POST", "/users", newUser(domain.RoleSuperAdmin), 403},
		{"admin creates operator", admin, "POST", "/users", newUser(domain.RoleOperator), 201},
		{"admin cannot create admin", admin, "POST", "/users", newUser(domain.RoleAdmin), 403},
		{"unknown role rejected", super, "POST", "/users", newUser("ROOT"), 400},
		{"short password rejected", super, "POST", "/users", map[string]any{"username": "x", "password": "123"}, 400},

		{"super edits admin", super, "PUT", path(admin), map[string]any{"full_name": "A"}, 200},
		{"super promotes operator", super, "PUT", path(op), map[string]any{"role": "ADMIN"}, 200},
		{"nobody edits superadmin", super, "PUT", path(super), map[string]any{"full_name": "S"}, 403},
		{"admin edits operator", admin, "PUT", path(op), map[string]any{"active": false}, 200},
		{"admin cannot promote operator", admin, "PUT", path(op), map[string]any{"role": "ADMIN"}, 403},
		{"admin cannot edit other admin", admin, "PUT", path(admin2), map[string]any{"full_name": "B"}, 403},
		{"admin edits own password", admin, "PUT", path(admin), map[string]any{"password": "newpass1"}, 200},
		{"admin cannot block self", admin, "PUT", path(admin), map[string]any{"active": false}, 400},
		{"admin cannot change own role", admin, "PUT", path(admin), map[string]any{"role": "OPERATOR"}, 400},

		{"super deletes admin", super, "DELETE", path(admin), nil, 200},
		{"super cannot delete self", super, "DELETE", path(super), nil, 400},
		{"admin deletes operator", admin, "DELETE", path(op), nil, 200},
		{"admin cannot delete admin", admin, "DELETE", path(admin2), nil, 403},
		{"admin cannot delete superadmin", admin, "DELETE", path(super), nil, 403},
		{"operator cannot delete operator", op, "DELETE", path(op), nil, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := do(t, newRoleApp(repo(), tc.actor), tc.method, tc.path, tc.body); got != tc.want {
				t.Fatalf("status %d, want %d", got, tc.want)
			}
		})
	}
}
