package gatewayapp

const guardianSceneID = "guardian"

func (s *runtimeComposition) newGuardianApprover() *guardianApprovalReviewer {
	reviewer := newGuardianApprovalApprover(s.sessions, s.authorities.diagnostics)
	reviewer.screenLog = s.authorities.guardianScreens
	return reviewer
}
