package pluginsdk

// A plugin's image is usually its binary alone (FROM scratch, as the official ones), with no
// CA certificates: Go then verifies TLS with these Mozilla roots, so a plugin can reach HTTPS
// services (S3, Telegram, IndexNow). Where the system has its own roots, those are used.
import _ "golang.org/x/crypto/x509roots/fallback"
