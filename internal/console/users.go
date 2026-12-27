package console

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/youngjun-99/krems3/internal/store"
)

const maxDisplayName = 256

func roleOK(role string) bool { return role == store.RoleAdmin || role == store.RoleViewer }

func userID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, notFound("no such user")
	}
	return id, nil
}

func (c *Console) listUsers(w http.ResponseWriter, r *http.Request, _ *principal) error {
	list, err := c.st.ListConsoleUsers(r.Context())
	if err != nil {
		return err
	}
	out := make([]userView, 0, len(list))
	for _, u := range list {
		out = append(out, toUserView(u))
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (c *Console) createUser(w http.ResponseWriter, r *http.Request, _ *principal) error {
	var req struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Role        string `json:"role"`
		Password    string `json:"password"`
	}
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	username := normalizeUsername(req.Username)
	if !usernameOK(username) {
		return invalid(usernameRule)
	}
	if len(req.DisplayName) > maxDisplayName {
		return invalid("the display name must be at most 256 bytes")
	}
	if !roleOK(req.Role) {
		return invalid("role must be admin or viewer")
	}
	if err := checkPassword(req.Password); err != nil {
		return err
	}
	hash, err := c.hash(req.Password)
	if err != nil {
		return err
	}
	u := &store.ConsoleUser{Username: username, DisplayName: req.DisplayName, Role: req.Role,
		PasswordHash: hash, MustChangePassword: true}
	if err := c.st.CreateConsoleUser(r.Context(), u); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return conflict("the username " + username + " is taken")
		}
		return err
	}
	writeJSON(w, http.StatusCreated, toUserView(u))
	return nil
}

func (c *Console) updateUser(w http.ResponseWriter, r *http.Request, p *principal) error {
	id, err := userID(r)
	if err != nil {
		return err
	}
	var req struct {
		DisplayName        *string `json:"display_name"`
		Role               *string `json:"role"`
		Password           *string `json:"password"`
		MustChangePassword *bool   `json:"must_change_password"`
	}
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	ch := store.ConsoleUserChange{DisplayName: req.DisplayName, Role: req.Role, MustChangePassword: req.MustChangePassword}
	if req.DisplayName != nil && len(*req.DisplayName) > maxDisplayName {
		return invalid("the display name must be at most 256 bytes")
	}
	if req.Role != nil && !roleOK(*req.Role) {
		return invalid("role must be admin or viewer")
	}
	if req.Password != nil {
		if err := checkPassword(*req.Password); err != nil {
			return err
		}
		hash, err := c.hash(*req.Password)
		if err != nil {
			return err
		}
		ch.PasswordHash, ch.ResetIdentity = &hash, true
	}
	if req.MustChangePassword != nil && *req.MustChangePassword && req.Password == nil {
		// Changing a password needs the current one, so this would lock an
		// account without any out.
		if u, err := c.st.GetConsoleUser(r.Context(), id); err != nil {
			return err
		} else if u.PasswordHash == "" {
			return conflict("this account signs in through single sign-on and has no password")
		}
	}
	u, err := c.st.UpdateConsoleUser(r.Context(), id, ch)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return notFound("no such user")
	case errors.Is(err, store.ErrLastAdmin):
		return conflict("the last admin cannot be demoted")
	case err != nil:
		return err
	}
	if req.Password != nil {
		keep := ""
		if id == p.user.ID {
			keep = p.session.ID
		}
		if err := c.sessions.revokeUser(r.Context(), id, keep); err != nil {
			return err
		}
	}
	c.sessions.forgetUser(id)
	writeJSON(w, http.StatusOK, toUserView(u))
	return nil
}

// updateMe lets any signed-in account change its own login id and display
// name, e.g. renaming the first account right after the first login.
// Sessions point at the account id, so they stay signed in.
func (c *Console) updateMe(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req struct {
		Username    *string `json:"username"`
		DisplayName *string `json:"display_name"`
	}
	if err := readJSON(w, r, 64<<10, &req); err != nil {
		return err
	}
	var ch store.ConsoleUserChange
	if req.Username != nil {
		username := normalizeUsername(*req.Username)
		if !usernameOK(username) {
			return invalid(usernameRule)
		}
		ch.Username = &username
	}
	if req.DisplayName != nil {
		if len(*req.DisplayName) > maxDisplayName {
			return invalid("the display name must be at most 256 bytes")
		}
		ch.DisplayName = req.DisplayName
	}
	u, err := c.st.UpdateConsoleUser(r.Context(), p.user.ID, ch)
	switch {
	case errors.Is(err, store.ErrConflict):
		return conflict("the username " + *ch.Username + " is taken")
	case err != nil:
		return err
	}
	if u.Username != p.user.Username {
		c.log.Info("console: account renamed", "from", p.user.Username, "to", u.Username)
	}
	c.sessions.forgetUser(u.ID)
	writeJSON(w, http.StatusOK, toUserView(u))
	return nil
}

func (c *Console) deleteUser(w http.ResponseWriter, r *http.Request, p *principal) error {
	id, err := userID(r)
	if err != nil {
		return err
	}
	if id == p.user.ID {
		return conflict("you cannot delete your own account")
	}
	switch err := c.st.DeleteConsoleUser(r.Context(), id); {
	case errors.Is(err, store.ErrNotFound):
		return notFound("no such user")
	case errors.Is(err, store.ErrLastAdmin):
		return conflict("the last admin cannot be deleted")
	case err != nil:
		return err
	}
	c.sessions.forgetUser(id) // its sessions went with it
	w.WriteHeader(http.StatusNoContent)
	return nil
}
