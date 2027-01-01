-- 0047_human_issuer — humans are keyed on (issuer, subject)
-- (SPEC-0033 REQ "Closing the Audited Surfaces" scenario "Same subject at two issuers" (F15); ADR-0038;
-- closes #428).
--
-- F15: humans.oidc_subject was unique across the whole instance, and each provider wrote its own
-- spelling of the subject there: the OIDC `sub` as issued, `github.com|<id>` for GitHub, `dev|local`
-- for the dev login. An OIDC `sub` is unique only within its issuer (OIDC Core 1.0 §2: "locally
-- unique ... never issued to a different identity by the same provider"), and a provider may let its
-- users choose one, so a second issuer — or a chosen subject — that presented a `sub` equal to an
-- existing human's was that human. The issuer joins the key. humans.issuer is the operator-form
-- issuer of SPEC-0033 REQ "Operator and User Profiles" (`https://id.example.com`, `github.com`) and
-- oidc_subject the bare subject.
--
-- The old unique constraint goes first, inside this same transaction: splitting `github.com|42`
-- into (`github.com`, `42`) makes that subject equal to an OIDC human's `42` if one exists, which the
-- old key allowed only because the spellings differed. The new index cannot fail to build: the old
-- key kept subjects distinct, the split keeps each provider's subjects distinct among themselves,
-- and two providers now differ in issuer.
--
-- Backfill, in order:
--   1. split the namespaced subjects: `github.com|<id>` → (`github.com`, `<id>`); `dev|local` →
--      (`dev`, `local`);
--   2. write GitHub session provenance the same way: sessions.issuer recorded `https://github.com/`,
--      which never matched the `github.com|<id>` operator format;
--   3. humans.issuer from the human's newest session that carries provenance (sessions.issuer,
--      0020).
-- A human left with no issuer after that is unknown provenance, not a guess: pre-provenance sessions
-- that were logged out since, and friend-intake requesters, who never hold a session. It is written
-- as '' and no login can reach it, since every provider names an issuer; docs/guides/15-upgrading.md
-- says how to attribute those rows by hand. Fail closed over a wrong guess: a guessed issuer is F15
-- again.
--
-- Every statement is idempotent: applied a second time it changes nothing.
--
-- Rollback: drop index humans_issuer_subject_key, fold the GitHub and dev subjects back into their
-- namespaced spellings (`github.com|`, `dev|`), restore the UNIQUE constraint on oidc_subject — which
-- refuses if two issuers have since minted the same subject, as it should: the old key would merge two
-- humans — and drop the NOT NULL on issuer (ALTER TABLE humans ALTER COLUMN issuer DROP NOT NULL): the
-- old binary's INSERT names no issuer, so left in place it turns away every human it has not yet seen,
-- at login and at friend intake. The column can stay, nullable; nothing reads it after a rollback. To
-- roll forward again, delete this file's row from schema_migrations so it re-applies: the old binary
-- wrote NULL where it named no issuer, and only this file's split and backfill pick those rows up.
--
-- @review-agent 12/31/2026 - Rollback notes said the column could stay as-is, which left the NOT
--   NULL in place over an INSERT that names no issuer; and said nothing about how to come forward
--   again, which needs the file re-applied.
ALTER TABLE humans ADD COLUMN IF NOT EXISTS issuer text;

ALTER TABLE humans DROP CONSTRAINT IF EXISTS humans_oidc_subject_key;

UPDATE humans
   SET issuer = 'github.com', oidc_subject = substr(oidc_subject, 12)
 WHERE oidc_subject LIKE 'github.com|%';

UPDATE humans
   SET issuer = 'dev', oidc_subject = substr(oidc_subject, 5)
 WHERE oidc_subject LIKE 'dev|%';

UPDATE sessions
   SET issuer = 'github.com'
 WHERE issuer IN ('https://github.com/', 'https://github.com');

UPDATE humans h
   SET issuer = s.issuer
  FROM (SELECT DISTINCT ON (human_id) human_id, issuer
          FROM sessions
         WHERE issuer IS NOT NULL AND issuer <> ''
         ORDER BY human_id, created_at DESC) s
 WHERE s.human_id = h.id
   AND h.issuer IS NULL;

UPDATE humans
   SET issuer = ''
 WHERE issuer IS NULL;

ALTER TABLE humans ALTER COLUMN issuer SET NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS humans_issuer_subject_key ON humans (issuer, oidc_subject);
