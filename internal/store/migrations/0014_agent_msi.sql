-- +goose Up
-- Windows MSI installs of the agent: install type 'msi' for agents and
-- release artifacts. The MSI packages of a release are described by a
-- second signed manifest (agent-release-msi.json), kept next to the main
-- one: agents released before MSI support refuse a main manifest that
-- lists a platform they do not know.
ALTER TABLE inventory_agents DROP CONSTRAINT IF EXISTS inventory_agents_install_type_check;
ALTER TABLE inventory_agents ADD CONSTRAINT inventory_agents_install_type_check
  CHECK (install_type IN ('', 'deb', 'rpm', 'binary', 'msi'));
ALTER TABLE inventory_agent_artifacts DROP CONSTRAINT IF EXISTS inventory_agent_artifacts_install_type_check;
ALTER TABLE inventory_agent_artifacts ADD CONSTRAINT inventory_agent_artifacts_install_type_check
  CHECK (install_type IN ('deb', 'rpm', 'binary', 'msi'));
ALTER TABLE inventory_agent_releases
  ADD COLUMN msi_manifest  bytea CHECK (octet_length(msi_manifest) <= 65536),
  ADD COLUMN msi_signature bytea CHECK (octet_length(msi_signature) = 64),
  ADD CONSTRAINT inventory_agent_releases_msi_pair CHECK ((msi_manifest IS NULL) = (msi_signature IS NULL));

-- +goose Down
DELETE FROM inventory_agent_artifacts WHERE install_type = 'msi';
UPDATE inventory_agents SET install_type = '' WHERE install_type = 'msi';
ALTER TABLE inventory_agent_releases DROP CONSTRAINT IF EXISTS inventory_agent_releases_msi_pair,
  DROP COLUMN IF EXISTS msi_signature, DROP COLUMN IF EXISTS msi_manifest;
ALTER TABLE inventory_agent_artifacts DROP CONSTRAINT IF EXISTS inventory_agent_artifacts_install_type_check;
ALTER TABLE inventory_agent_artifacts ADD CONSTRAINT inventory_agent_artifacts_install_type_check
  CHECK (install_type IN ('deb', 'rpm', 'binary'));
ALTER TABLE inventory_agents DROP CONSTRAINT IF EXISTS inventory_agents_install_type_check;
ALTER TABLE inventory_agents ADD CONSTRAINT inventory_agents_install_type_check
  CHECK (install_type IN ('', 'deb', 'rpm', 'binary'));
