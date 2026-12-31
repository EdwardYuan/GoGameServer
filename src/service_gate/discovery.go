package service_gate

func (s *ServiceGate) gameCandidate() string {
	if s.gameTarget != "" {
		return s.directory.Candidate("game", s.gameTarget)
	}
	return s.directory.RoundRobin("game", s.nextRequest.Load())
}
