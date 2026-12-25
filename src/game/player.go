package game

type Player struct {
	identity string
	// PlayerId is the optional numeric character ID used by game logic.
	PlayerId int64
	Name     string
}

// Identity is the stable player ID returned by the Game identity verifier.
func (p *Player) Identity() string {
	return p.identity
}
