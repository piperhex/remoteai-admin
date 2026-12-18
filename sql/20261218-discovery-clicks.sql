-- One counter per Beijing day, card, platform and pseudonymous visitor.
CREATE TABLE IF NOT EXISTS discovery_card_clicks (
    day date NOT NULL,
    card varchar(32) NOT NULL,
    platform varchar(16) NOT NULL,
    visitor bytea NOT NULL CHECK (octet_length(visitor) = 32),
    clicks bigint NOT NULL CHECK (clicks > 0),
    PRIMARY KEY (day, card, platform, visitor)
);
