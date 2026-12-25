package game

// Agent owns the in-memory business state of one player for the lifetime of
// their session. The Game executor owns it; transport connections live at Gate.
type Agent struct {
	player *Player
}

// Player returns the same object across reconnects and connection replacement.
// Access it only from the owning Game executor.
func (a *Agent) Player() *Player {
	return a.player
}

// AgentManager indexes players by their verified identity. One Game instance
// owns one manager and accesses it from its business loop.
type AgentManager struct {
	agents map[string]*Agent
}

func NewAgentManager() *AgentManager {
	return &AgentManager{agents: make(map[string]*Agent)}
}

func (m *AgentManager) GetAgent(playerID string) (*Agent, bool) {
	agent, ok := m.agents[playerID]
	return agent, ok
}

func (m *AgentManager) GetPlayer(playerID string) (*Player, bool) {
	agent, ok := m.GetAgent(playerID)
	if !ok {
		return nil, false
	}
	return agent.Player(), true
}

func (m *AgentManager) CreateAgent(playerID string) *Agent {
	if agent, exists := m.agents[playerID]; exists {
		return agent
	}
	agent := &Agent{player: &Player{identity: playerID}}
	m.agents[playerID] = agent
	return agent
}

func (m *AgentManager) RemoveAgent(playerID string) {
	delete(m.agents, playerID)
}
