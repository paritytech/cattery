package trays

import (
	"cattery/lib/config"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"time"
)

type Tray struct {
	Id           string `bson:"id"`
	TrayTypeName string `bson:"trayTypeName"`

	ProviderName   string     `bson:"providerName"`
	GitHubOrgName  string     `bson:"gitHubOrgName"`
	GitHubRunnerId int64      `bson:"gitHubRunnerId"`
	JobRunId       int64      `bson:"jobRunId"`
	JobName        string     `bson:"jobName"`
	WorkflowRunId  int64      `bson:"workflowRunId"`
	WorkflowName   string     `bson:"workflowName"`
	Repository     string     `bson:"repository"`
	Status         TrayStatus `bson:"status"`
	StatusChanged  time.Time  `bson:"statusChanged"`

	ProviderData map[string]string `bson:"providerData"`

	// Token is the tray's own agent token: the agent sends it with every
	// request, and the server accepts a request for this tray only with it.
	// It is not stored. It is set on the tray NewTray returns, for the
	// provider to hand to the machine, and is empty on a tray read back from
	// the repository.
	Token string `bson:"-"`
	// TokenHash is what the server keeps to check Token against.
	TokenHash string `bson:"tokenHash"`
}

func NewTray(trayType config.TrayType) (*Tray, error) {
	b := make([]byte, 8)
	_, err := rand.Read(b)
	if err != nil {
		return nil, fmt.Errorf("failed to generate tray ID: %w", err)
	}

	id := hex.EncodeToString(b)

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, fmt.Errorf("failed to generate tray token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	return &Tray{
		Id:            fmt.Sprintf("%s-%s", trayType.Name, id),
		TrayTypeName:  trayType.Name,
		ProviderName:  trayType.Provider,
		Status:        TrayStatusCreating,
		GitHubOrgName: trayType.GitHubOrg,
		ProviderData:  make(map[string]string),
		Token:         token,
		TokenHash:     HashToken(token),
	}, nil
}

// HashToken returns the form of an agent token that is stored on the tray.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CheckToken reports whether token is this tray's agent token. A tray with no
// stored hash accepts nothing.
func (tray *Tray) CheckToken(token string) bool {
	if tray.TokenHash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(HashToken(token)), []byte(tray.TokenHash)) == 1
}

// TrayType returns the configuration for this tray's type from the current config.
// Returns nil if the tray type no longer exists in config.
func (tray *Tray) TrayType() *config.TrayType {
	return config.Get().GetTrayType(tray.TrayTypeName)
}

// TrayConfig returns the provider-specific config (DockerTrayConfig, GoogleTrayConfig, etc.).
// Returns nil if the tray type no longer exists in config.
func (tray *Tray) TrayConfig() config.TrayConfig {
	tt := tray.TrayType()
	if tt == nil {
		return nil
	}
	return tt.Config
}

func (tray *Tray) String() string {
	return fmt.Sprintf("id: %s, trayTypeName: %s, status: %s, gitHubOrgName: %s, statusChanged: %s",
		tray.Id, tray.TrayTypeName, tray.Status, tray.GitHubOrgName, tray.StatusChanged.Format(time.RFC3339))
}
