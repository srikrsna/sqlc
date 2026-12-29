-- name: GetAccountByID :one
SELECT * FROM accounts WHERE id = $1;

-- name: CreateAccount :one
INSERT INTO accounts (id, org_name, status, tags, metadata, seats)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;
