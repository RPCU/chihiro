// Package handshake is what Chihiro and the program inside a terminal pod
// (terminal/) say to each other before the user takes over.
package handshake

// Ready is printed by the pod once its terminal no longer echoes. Chihiro
// waits for it, then sends one line: base64 of a JSON Connection.
const Ready = "\x00chihiro-terminal-ready\x00"

// Connection carries the user's own token. Never log it.
type Connection struct {
	Cluster string `json:"cluster"`
	Server  string `json:"server"`
	CAData  string `json:"caData"`
	User    string `json:"user"`
	Token   string `json:"token"`
}
