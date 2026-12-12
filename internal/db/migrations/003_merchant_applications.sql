-- Merchant self-service onboarding applications. Applications are not merchant
-- accounts and receive no API credentials until reviewed and approved by an operator.
CREATE TABLE merchant_applications (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    business_name       text NOT NULL CHECK (length(business_name) BETWEEN 2 AND 120),
    contact_name        text NOT NULL CHECK (length(contact_name) BETWEEN 2 AND 120),
    contact_email       text NOT NULL,
    phone               text NOT NULL,
    country             text NOT NULL DEFAULT 'Kenya',
    website             text NOT NULL DEFAULT '',
    business_type       text NOT NULL,
    monthly_volume      text NOT NULL,
    plan_id             text NOT NULL REFERENCES fee_plans(id),
    notes               text NOT NULL DEFAULT '',
    status              text NOT NULL DEFAULT 'submitted'
                            CHECK (status IN ('submitted','reviewing','approved','rejected')),
    review_note         text NOT NULL DEFAULT '',
    reviewed_at         timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX merchant_applications_status_created_idx
    ON merchant_applications(status, created_at DESC);
CREATE INDEX merchant_applications_email_idx
    ON merchant_applications(lower(contact_email), created_at DESC);
