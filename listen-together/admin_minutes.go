package main

// POST /api/admin/users/{id}/minutes — set one account's leaderboard minutes.
//
// The board is a high-water (the presence writer never lowers a row), which is
// right for honest publishes but leaves a row stuck when a total was pushed
// long ago by an install that has since been reinstalled or cleared — the row
// then sits above the account's real number forever. The leaderboard reset
// fixes every row at once; this fixes one row without touching anyone else's.
//
// The account's own devices keep publishing, so the row should be set to what
// their app reports: a row set below the client's published total rides back
// up on the next ping, which is the intended guard against typos erasing real
// listening.

import (
	"encoding/json"
	"net/http"
	"strconv"
)

func handleAdminUserMinutes(w http.ResponseWriter, r *http.Request) {
	if !adminControlAuthorized(w, r) {
		return
	}
	db := accountsDB()
	if db == nil {
		jsonError(w, http.StatusServiceUnavailable, "admin_users_disabled", "This action requires the configured Postgres account store.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		jsonError(w, http.StatusUnprocessableEntity, "bad_user_id", "That is not a user id.")
		return
	}
	var body struct {
		Minutes *float64 `json:"minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Minutes == nil {
		jsonError(w, http.StatusUnprocessableEntity, "bad_request", `Body must be {"minutes": <number>}.`)
		return
	}
	minutes := *body.Minutes
	if minutes < 0 || minutes > 600_000 {
		// ~10,000 hours is not listening history, only a corrupted publish.
		jsonError(w, http.StatusUnprocessableEntity, "bad_range", "Minutes must be between 0 and 600000.")
		return
	}
	ms := int64(minutes * 60000.0)

	var vault, name string
	err = db.QueryRowContext(r.Context(),
		`SELECT COALESCE(vault_id, ''), COALESCE(name, '') FROM app_users WHERE id = $1`, id,
	).Scan(&vault, &name)
	if err != nil {
		jsonError(w, http.StatusNotFound, "no_such_account", "No account with that id.")
		return
	}
	if vault == "" {
		// No vault id means no board identity: the account has never
		// published, so there is no row to correct.
		jsonError(w, http.StatusUnprocessableEntity, "no_vault", "This account has never published to the board.")
		return
	}
	// Only ms changes on an existing row — the board name the listener chose
	// (their nickname, not the account name) stays exactly as it is.
	if _, err := db.ExecContext(r.Context(), `
INSERT INTO app_leaderboard (id, name, ms) VALUES ($1, $2, $3)
ON CONFLICT (id) DO UPDATE SET ms = EXCLUDED.ms`, vault, name, ms); err != nil {
		jsonError(w, http.StatusInternalServerError, "server_error", "Could not write the board row.")
		return
	}
	// The in-memory board is authoritative between flushes: update it too,
	// or the public leaderboard would keep the old total until a restart.
	updated := leaderboardStore.SetMinutesByID(vault, ms)
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "id": id, "vaultId": vault, "ms": ms, "minutes": minutes, "rows": updated})
}
