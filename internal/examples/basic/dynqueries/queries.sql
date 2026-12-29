-- name: ListAccounts :many
-- dynamic: select, order
SELECT id, org_name, status, tags, metadata, seats, verified_at, create_time, update_time
FROM accounts
WHERE sqlc.arg('__filter')
ORDER BY create_time DESC, id ASC
LIMIT sqlc.arg('limit');

-- name: ListCredentialsWithChangeRequest :many
-- dynamic: order
SELECT sqlc.embed(c), sqlc.embed(cr)
FROM credentials c
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE c.account_id = sqlc.arg('account_id')
  AND sqlc.arg('__filter')
LIMIT sqlc.arg('limit');

-- name: ListRecipientStats :many
-- dynamic: select, order
WITH scoped AS (
    SELECT id, recipient_email, published, void, create_time
    FROM credentials
    WHERE sqlc.arg('__creds')
)
SELECT recipient_email,
       COUNT(*)::bigint AS total_count,
       MAX(create_time) AS latest_create_time
FROM scoped
GROUP BY recipient_email
HAVING sqlc.arg('__agg')
ORDER BY recipient_email ASC
LIMIT sqlc.arg('limit');

-- name: UpdateAccount :one
-- dynamic: update(*)
UPDATE accounts
SET update_time = clock_timestamp()
WHERE sqlc.arg('__filter')
RETURNING *;

-- name: DeleteCredentials :execrows
DELETE FROM credentials
WHERE sqlc.arg('__filter');
