package service_gate

func (s *ServiceGate) gameCandidate() string {
	return s.directory.Candidate("game", s.gameTarget)
}
