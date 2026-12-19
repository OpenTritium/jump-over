package engine

import (
	"strings"

	"github.com/OpenTritium/jump-over/internal/model"
)

func targetLabel(target model.Target) string {
	if target.Asset.Name != "" {
		return target.Asset.Name
	}
	return target.Asset.ID
}

func accountLabel(target model.Target) string {
	switch {
	case target.Account.Username != "":
		return target.Account.Username
	case target.Account.Name != "":
		return target.Account.Name
	default:
		return target.Account.ID
	}
}

// checkProtocol enforces the protocol list resolved by the gateway.
func checkProtocol(target model.Target, protocol string) error {
	for _, granted := range target.Protocols {
		if strings.EqualFold(granted, protocol) {
			return nil
		}
	}
	available := "none"
	if len(target.Protocols) > 0 {
		available = strings.Join(target.Protocols, ", ")
	}
	return model.Errorf("PERMISSION_DENIED", "account %s on asset %s is not authorized for %s; authorized protocols: %s", accountLabel(target), targetLabel(target), protocol, available)
}

// checkAccountAction enforces the action list returned by JumpServer.
func checkAccountAction(target model.Target, action string) error {
	for _, granted := range target.Account.Actions {
		if strings.EqualFold(granted, action) {
			return nil
		}
	}
	available := "none"
	if len(target.Account.Actions) > 0 {
		available = strings.Join(target.Account.Actions, ", ")
	}
	return model.Errorf("PERMISSION_DENIED", "account %s on asset %s lacks the %q permission; authorized actions: %s", accountLabel(target), targetLabel(target), action, available)
}

// fileActionPermission maps file operations to JumpServer account actions.
// List/stat require only the SFTP protocol; mutation actions follow Koko's
// SFTP permission checks.
func fileActionPermission(action string) string {
	switch action {
	case "get":
		return "download"
	case "put", "mkdir", "mv":
		return "upload"
	case "rm":
		return "delete"
	default:
		return ""
	}
}
