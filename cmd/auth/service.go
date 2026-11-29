package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/Heros-Tempus/My-Twitch-Bot/internal/database"
	"github.com/Heros-Tempus/My-Twitch-Bot/internal/models"
	"github.com/Heros-Tempus/My-Twitch-Bot/internal/pubsub"
)

func (a *App) loadOAuth(botID string) {
	clientID := os.Getenv("CLIENT_ID")
	clientSecret := os.Getenv("CLIENT_SECRET")

	authRow, err := a.db.GetAuth(context.Background(), botID)
	if err == nil {
		
		token, err1 := decryptDBField(authRow.OauthKey, authRow.TwitchBotAccountID, "oauth_key", a.encKey)
		refresh, err2 := decryptDBField(authRow.OauthRefreshKey, authRow.TwitchBotAccountID, "oauth_refresh_key", a.encKey)
		secret, err3 := decryptDBField(authRow.TwitchClientSecret, authRow.TwitchBotAccountID, "twitch_client_secret", a.encKey)
		if err1 == nil && err2 == nil && err3 == nil {
			a.oauth = models.OAuthToken{
				BotAccountID: authRow.TwitchBotAccountID,
				OwnerID:      authRow.TwitchOwnerID,
				Token:        token,
				Refresh:      refresh,
				ClientID:     authRow.TwitchClientID,
				ClientSecret: secret,
				ExpiresAt:    authRow.OauthExpiresAt.Time,
			}
			if refreshErr := a.refreshOAuth(); refreshErr == nil {
				log.Printf("Failed to refresh DB token: %v", refreshErr)
				return
			}
		} else {
			log.Printf("Failed to decrypt DB auth row (stale plaintext or wrong key): key=%v refresh=%v secret=%v", err1, err2, err3)
		}
	} else {
		log.Printf("No valid auth found in DB for bot %s.", botID)
	}

	err = a.runManualAuthFlow(botID, clientID, clientSecret)
	if err == nil {
		encSecret, err1 := encryptDBField(clientSecret, botID, "twitch_client_secret", a.encKey)
		encToken, err2 := encryptDBField(a.oauth.Token, botID, "oauth_key", a.encKey)
		encRefresh, err3 := encryptDBField(a.oauth.Refresh, botID, "oauth_refresh_key", a.encKey)
		if err1 != nil || err2 != nil || err3 != nil {
			log.Printf("Warning: Failed to encrypt token for DB insert: %v %v %v", err1, err2, err3)
			return
		}
		_, dbErr := a.db.SetAuth(context.Background(), database.SetAuthParams{
			TwitchBotAccountID: botID,
			TwitchOwnerID:      a.oauth.OwnerID,
			TwitchClientID:     clientID,
			TwitchClientSecret: encSecret,
			OauthKey:           encToken,
			OauthRefreshKey:    encRefresh,
		})
		if dbErr != nil {
			log.Printf("Warning: Failed to save newly granted token to DB: %v", dbErr)
		}
		return
	}

	log.Printf("Manual authorization failed or timed out: %v", err)
	a.loadEnvOAuth(botID)
}

func (a *App) loadEnvOAuth(botID string) {
	log.Println("Falling back to .env authentication data...")
	a.oauth = models.OAuthToken{
		BotAccountID: botID,
		OwnerID:      os.Getenv("OWNER_ID"),
		Token:        os.Getenv("OAUTH_KEY"),
		Refresh:      os.Getenv("OAUTH_REFRESH_KEY"),
		ClientID:     os.Getenv("CLIENT_ID"),
		ClientSecret: os.Getenv("CLIENT_SECRET"),
	}
	err := a.refreshOAuth()
	if err != nil {
		log.Printf("Critical: Failed to refresh OAuth token from .env: %v", err)
		a.publishOAuth(err)
		return
	}
}

func (a *App) refreshOAuth() error {
	newOauth, err := refreshOath(a.oauth)
	if err != nil {
		log.Printf("Error refreshing OAuth token: %v", err)
		a.publishOAuth(err)
		return err
	}

	encToken, err1 := encryptDBField(newOauth.Token, newOauth.BotAccountID, "oauth_key", a.encKey)
	encRefresh, err2 := encryptDBField(newOauth.Refresh, newOauth.BotAccountID, "oauth_refresh_key", a.encKey)
	encClientSecret, err3 := encryptDBField(newOauth.ClientSecret, newOauth.BotAccountID, "twitch_client_secret", a.encKey)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err1 != nil || err2 != nil || err3 != nil {
		log.Printf("Error encrypting refreshed token for DB: %v %v %v", err1, err2, err3)
	} else {
		log.Println("Persisting encrypted refreshed OAuth token to PostgreSQL...")
		if err := a.db.RefreshOauth(ctx, database.RefreshOauthParams{
			OauthKey:           encToken,
			OauthRefreshKey:    encRefresh,
			TwitchClientSecret: encClientSecret,
			TwitchBotAccountID: newOauth.BotAccountID,
		}); err != nil {
			log.Printf("Error updating database with new OAuth token: %v", err)
		} else {
			log.Println("Successfully persisted encrypted OAuth token to PostgreSQL.")
		}
	}

	a.oauth = newOauth
	log.Println("Successfully refreshed OAuth token. Publishing update...")
	a.publishOAuth(nil)
	log.Println("Successfully published refreshed OAuth token.")
	return nil
}

func encryptDBField(plain, accountID, column string, encKey []byte) (string, error) {
	aad := []byte(accountID + "\x00" + column)
	sealed, err := pubsub.EncryptGCM([]byte(plain), encKey, aad)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptDBField(encoded, accountID, column string, encKey []byte) (string, error) {
	aad := []byte(accountID + "\x00" + column)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("decode %s: %w", column, err)
	}
	plain, err := pubsub.DecryptGCM(raw, encKey, aad)
	if err != nil {
		return "", fmt.Errorf("decrypt %s: %w", column, err)
	}
	return string(plain), nil
}

func (a *App) run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			remaining := time.Until(a.oauth.ExpiresAt)
			if a.oauth.ExpiresAt.Before(time.Now().Add(10 * time.Minute)) {
				log.Printf("Token expiring in %v. Refreshing OAuth token...", remaining.Round(time.Second))
				a.refreshOAuth()
			} else {
				log.Printf("OAuth service healthy. Token active for another %v", remaining.Round(time.Second))
			}

		case <-a.refreshChan:
			log.Println("Received immediate refresh request from microservice. Refreshing...")
			a.refreshOAuth()

		case <-ctx.Done():
			log.Println("Received shutdown signal. Shutting down...")
			return
		}
	}
}
