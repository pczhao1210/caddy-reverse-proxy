package config

import (
	"fmt"
	"strings"

	"github.com/aidockerfarm/gateway/internal/model"
)

const (
	MinGatewayTokenLength = 32
	MaxGatewayTokenLength = 512
)

// Gateway tokens are embedded in Caddy header matchers, which expand
// placeholders and treat leading or trailing '*' as wildcards, so only
// characters without matcher meaning are accepted.
func ValidateGatewayToken(field string, token string) error {
	if len(token) < MinGatewayTokenLength || len(token) > MaxGatewayTokenLength {
		return fmt.Errorf("%s must contain %d to %d characters", field, MinGatewayTokenLength, MaxGatewayTokenLength)
	}
	for index := 0; index < len(token); index++ {
		if !gatewayTokenCharacter(token[index]) {
			return fmt.Errorf("%s may contain only letters, digits, '.', '_', '~', and '-'", field)
		}
	}
	return nil
}

func gatewayTokenCharacter(character byte) bool {
	switch {
	case character >= 'A' && character <= 'Z', character >= 'a' && character <= 'z', character >= '0' && character <= '9':
		return true
	}
	switch character {
	case '.', '_', '~', '-':
		return true
	default:
		return false
	}
}

var reservedProtectedHeaderNames = []string{"Authorization", "X-Admin-Token", "Host", "Cookie", "Connection", "Content-Length", "Transfer-Encoding"}

func validateAuthSecrets(auth model.AuthConfig) error {
	if auth.AdminToken != "" {
		if err := ValidateGatewayToken("auth.adminToken", auth.AdminToken); err != nil {
			return err
		}
	}
	for index, token := range auth.AdminTokens {
		if err := ValidateGatewayToken(fmt.Sprintf("auth.adminTokens[%d]", index), token); err != nil {
			return err
		}
	}
	name := auth.ProtectedRoutes.AdditionalHeaderName
	value := auth.ProtectedRoutes.AdditionalHeaderValue
	if (name == "") != (value == "") {
		return fmt.Errorf("protected route custom header requires both name and value")
	}
	if name == "" {
		return nil
	}
	if !validHeaderName(name) {
		return fmt.Errorf("protected route custom header name %q is not a valid HTTP header name", name)
	}
	for _, reserved := range reservedProtectedHeaderNames {
		if strings.EqualFold(name, reserved) {
			return fmt.Errorf("protected route custom header name %q is reserved", name)
		}
	}
	return ValidateGatewayToken("protected route custom header value", value)
}

func validHeaderName(name string) bool {
	return validHTTPToken(strings.ToUpper(name))
}
