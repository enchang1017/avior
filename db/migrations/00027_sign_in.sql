-- +goose Up
-- How each session was opened: through the password endpoint, the Google
-- Workspace OpenID Connect callback, or an assertion from Google Cloud
-- Identity-Aware Proxy. A session row is deleted on sign-out and swept on
-- expiry, so the method is recorded here, where it outlives the session.
--
-- Rows are never revised. Accounts are disabled rather than deleted, so the
-- cascade only follows an account that is itself purged, and deletion is left
-- to it rather than refused.
CREATE TABLE sign_in (
    id         uuid PRIMARY KEY,
    user_id    uuid        NOT NULL REFERENCES app_user (id) ON DELETE CASCADE,
    -- Not a foreign key: the session goes long before this row does.
    session_id uuid        NOT NULL,
    method     text        NOT NULL,
    signed_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT sign_in_method_known CHECK (method IN ('password', 'google', 'iap'))
);

CREATE INDEX sign_in_user_idx ON sign_in (user_id, signed_at DESC);

CREATE TRIGGER sign_in_is_not_revised
    BEFORE UPDATE ON sign_in
    FOR EACH ROW EXECUTE FUNCTION refuse_mutation();

-- +goose Down
DROP TRIGGER sign_in_is_not_revised ON sign_in;
DROP TABLE sign_in;
