CREATE TABLE player_profiles (
    player_id VARBINARY(128) NOT NULL PRIMARY KEY,
    name VARCHAR(96) CHARACTER SET utf8mb4 NOT NULL,
    revision BIGINT UNSIGNED NOT NULL,
    CHECK (OCTET_LENGTH(player_id) BETWEEN 1 AND 128),
    CHECK (OCTET_LENGTH(name) BETWEEN 1 AND 96),
    CHECK (revision > 0)
) ENGINE=InnoDB;

CREATE TABLE schema_version (
    id TINYINT UNSIGNED NOT NULL PRIMARY KEY,
    version INT UNSIGNED NOT NULL,
    CHECK (id = 1)
) ENGINE=InnoDB;

INSERT INTO schema_version (id, version) VALUES (1, 1);
