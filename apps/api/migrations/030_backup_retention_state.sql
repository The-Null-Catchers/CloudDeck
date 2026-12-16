-- Retention marks a backup 'expiring' before asking the agent to delete its
-- archive, so a restore can no longer start against an object being removed.
ALTER TABLE backups DROP CONSTRAINT IF EXISTS backups_status_check;
ALTER TABLE backups
  ADD CONSTRAINT backups_status_check CHECK(status IN ('pending','running','verifying','successful','failed','expiring'));
ALTER TABLE backups ADD COLUMN expiring_since timestamptz;
ALTER TABLE backups
  ADD CONSTRAINT backups_expiring_since_check CHECK((status='expiring')=(expiring_since IS NOT NULL));
CREATE INDEX backups_stale_running_idx ON backups(started_at) WHERE status='running';
CREATE INDEX backups_stale_expiring_idx ON backups(expiring_since) WHERE status='expiring';
CREATE INDEX backup_restores_stale_running_idx ON backup_restores(started_at) WHERE status='running';
