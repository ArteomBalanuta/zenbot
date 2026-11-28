package room

// UserSnapshot is the shared, immutable-at-return view of one managed room's
// users. The room directory produces it and the room_users tool consumes it.
type UserSnapshot struct {
	Room  string
	Users []string
}
