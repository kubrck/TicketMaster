package utils

import "golang.org/x/crypto/bcrypt"

func HashPassword(password string) (string, error) {
	bytes, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(bytes), err
}

// noPasswordHash is the hash of a random value nobody kept, at bcrypt.DefaultCost like the real ones.
const noPasswordHash = "$2a$10$BOQBQ./oWBdVVN7b.ihOjO4tWjFdQ56txN3PUQHuYTg//WwF0DNya"

// CheckPasswordHash reports whether the password matches the hash. An empty hash (no such account,
// or a Google-only one) never matches but takes as long, so the time doesn't tell which emails exist.
func CheckPasswordHash(password, hash string) bool {
	if hash == "" {
		_ = bcrypt.CompareHashAndPassword([]byte(noPasswordHash), []byte(password))
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}
