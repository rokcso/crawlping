package main

// The admin password, and nothing else.
//
// It is Argon2id with the parameters OWASP names as its floor: 19 MiB of memory,
// two passes, one lane. Memory hardness is the point - a GPU or an ASIC gets far
// less of an advantage against it than against a hash that only costs CPU. The
// parameters are stored in the hash itself, so raising them later verifies old
// passwords against the parameters they were made with and rehashes on the next
// successful login instead of locking everyone out.
//
// The encoding is the PHC string format, which is what the reference Argon2
// implementation prints and what everyone else parses:
//
//	$argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>
//
// The password never reaches a log line, an error message or a URL. It arrives
// from a terminal that does not echo it (see admin.go) or from a form over a
// connection the operator controls.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	// OWASP's floor for Argon2id, as of the 2026 cheat sheet: m=19456 KiB (19 MiB),
	// t=2, p=1. The other combinations it lists as equivalent trade memory for
	// passes; this one is chosen because two passes keep a wrong password cheap
	// enough that the login form stays usable on a small VPS.
	argonMemory  uint32 = 19456
	argonTime    uint32 = 2
	argonThreads uint8  = 1

	// argonKeyLen is the tag length. 32 bytes matches the digest the algorithm's
	// own test vectors use and is comfortably above any claim of collision risk.
	argonKeyLen uint32 = 32

	// argonSaltLen is the salt. 16 bytes is the floor the same cheat sheet names;
	// it is per password, so two operators with the same password get different
	// hashes.
	argonSaltLen = 16

	// minAdminPasswordLength is what the setter accepts. Long enough that the
	// memory-hard function is doing its job rather than being the only thing
	// between a guesser and the panel, short enough not to be an obstacle.
	minAdminPasswordLength = 12
)

var (
	errWrongPassword   = errors.New("password does not match")
	errPasswordTooWeak = fmt.Errorf("the password needs at least %d characters", minAdminPasswordLength)
	errBadHashFormat   = errors.New("stored password hash is not in the expected format")
)

// hashPassword turns a password into a PHC string. A failure means the system's
// entropy source failed, which is worth refusing over rather than continuing with
// a predictable salt.
func hashPassword(password string) (string, error) {
	if len(password) < minAdminPasswordLength {
		return "", errPasswordTooWeak
	}

	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("read a salt: %w", err)
	}

	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)

	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// verifyPassword reports whether password matches the stored hash, and whether
// that hash was made with weaker parameters than this build uses now - which is
// how a login upgrades an old hash without anyone having to reset anything.
//
// A malformed hash is an error rather than a mismatch: it means the stored value
// was corrupted or written by something that is not this program, and answering
// "wrong password" would send an operator looking at the wrong thing.
func verifyPassword(encoded, password string) (ok bool, needsRehash bool, err error) {
	params, salt, want, err := parsePasswordHash(encoded)
	if err != nil {
		return false, false, err
	}

	got := argon2.IDKey([]byte(password), salt, params.time, params.memory, params.threads, uint32(len(want)))

	// Constant time, so a wrong password cannot be narrowed down by timing the
	// comparison byte by byte.
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false, nil
	}

	stale := params.memory < argonMemory || params.time < argonTime || params.threads < argonThreads

	return true, stale, nil
}

type argonParams struct {
	memory  uint32
	time    uint32
	threads uint8
}

// parsePasswordHash reads the PHC string written by hashPassword. It accepts a
// hash whose parameters differ from the current ones, which is the whole reason
// the parameters are in the string: raising the cost must not lock the operator
// out of their own panel.
func parsePasswordHash(encoded string) (argonParams, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	// ["", "argon2id", "v=19", "m=..,t=..,p=..", salt, hash]
	if len(parts) != 6 || parts[0] != "" {
		return argonParams{}, nil, nil, errBadHashFormat
	}
	if parts[1] != "argon2id" {
		return argonParams{}, nil, nil, fmt.Errorf("%w: algorithm is %q, not argon2id", errBadHashFormat, parts[1])
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return argonParams{}, nil, nil, errBadHashFormat
	}
	if version != argon2.Version {
		return argonParams{}, nil, nil, fmt.Errorf("%w: version %d, this build writes %d", errBadHashFormat, version, argon2.Version)
	}

	var params argonParams
	var threads int
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &params.memory, &params.time, &threads); err != nil {
		return argonParams{}, nil, nil, errBadHashFormat
	}
	if threads < 1 || threads > 255 {
		return argonParams{}, nil, nil, fmt.Errorf("%w: parallelism %d is out of range", errBadHashFormat, threads)
	}
	params.threads = uint8(threads)

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return argonParams{}, nil, nil, errBadHashFormat
	}

	hash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return argonParams{}, nil, nil, errBadHashFormat
	}
	if len(hash) == 0 {
		return argonParams{}, nil, nil, errBadHashFormat
	}

	return params, salt, hash, nil
}

// passwordResetHint is what the login form says when no password has been set
// yet, and what `doctor` prints. It is one string so the two cannot drift apart.
func passwordResetHint(configPath string) string {
	return "no admin password is set; run: crawlping admin set-password -config " + configPath
}
