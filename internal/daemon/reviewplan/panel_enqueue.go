package reviewplan

type ExperimentJobPlan struct {
	Agent                 string
	Model                 string
	Provider              string
	Reasoning             string
	ReviewType            string
	MinSeverity           string
	BackupAgent           string
	BackupModel           string
	PanelName             string
	PanelMemberName       string
	PanelMemberIndex      int
	PanelMemberConfigJSON string
	JobType               string
}

type ExperimentReviewPlan struct {
	Members   []ExperimentJobPlan
	Synthesis ExperimentJobPlan
}
