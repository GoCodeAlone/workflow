-- Capture an immutable tenant scope without changing or deleting historical rows.
-- No foreign key: audit entries retain their original scope after tenant deletion.
ALTER TABLE audit_log ADD COLUMN company_id UUID;

-- Only direct existing company/organization identities are authoritative for
-- legacy records. Do not infer historical project/workflow ownership from
-- current mutable ancestry, actor memberships, or arbitrary JSON details.
UPDATE audit_log a SET company_id = c.id
FROM companies c
WHERE a.resource_id = c.id AND (
    a.resource_type = 'company'
    OR (a.resource_type = 'organization' AND EXISTS (
        SELECT 1 FROM companies parent WHERE parent.id = c.owner_id AND parent.id <> c.id
    ))
);

CREATE INDEX idx_audit_company_created ON audit_log(company_id, created_at DESC)
WHERE company_id IS NOT NULL;
