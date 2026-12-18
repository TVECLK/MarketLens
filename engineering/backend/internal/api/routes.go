package api

import (
	"marketlens-go-backend/internal/auth"

	"github.com/gin-gonic/gin"
)

type crudHandlers struct {
	Create gin.HandlerFunc
	List   gin.HandlerFunc
	Get    gin.HandlerFunc
	Update gin.HandlerFunc
	Delete gin.HandlerFunc
}

// registerCRUD wires the standard five routes for a flat-lookup or
// hierarchy resource: reads are public, writes need auth + a
// "<scope>:<action>" scope.
func registerCRUD(rg *gin.RouterGroup, path, scope string, verifier *auth.Verifier, h crudHandlers) {
	if h.Create == nil || h.List == nil || h.Get == nil || h.Update == nil || h.Delete == nil {
		panic("registerCRUD " + path + ": all five handlers are required")
	}

	g := rg.Group(path)
	g.GET("", h.List)
	g.GET("/:id", h.Get)
	g.POST("", auth.AuthRequired(verifier), auth.RequireScope(scope+":create"), h.Create)
	g.PUT("/:id", auth.AuthRequired(verifier), auth.RequireScope(scope+":update"), h.Update)
	g.DELETE("/:id", auth.AuthRequired(verifier), auth.RequireScope(scope+":delete"), h.Delete)
}

// RegisterRoutes attaches every API route and its middleware to r.
func RegisterRoutes(r *gin.Engine, h *Handler, verifier *auth.Verifier) {
	// Kubernetes probes: unversioned, outside /api/v1
	r.GET("/healthz", h.HealthzHandler)
	r.GET("/readyz", h.ReadyzHandler)

	v1 := r.Group("/api/v1")
	{
		// Dashboard endpoints
		v1.GET("/vacancy-trend", h.GetVacancyTrendHandler)
		v1.GET("/total-vacancy", h.GetTotalVacancyCountHandler)
		v1.GET("/dashboard-card-data", h.GetDashboardCardDataHandler)
		v1.GET("/analytics/:standard/vacancy-summary", h.GetJobCountByDateRangeHandler)
		v1.GET("/:standard/:level/:id/total-job-count", h.GetTotalJobCountByLevelHandler)
		v1.GET("/:standard/:level/:id/children", h.GetLevelChildrenHandler)
		v1.GET("/:standard/:level/:id/employment-sector", h.GetEmploymentSectorByLevelHandler)
		v1.GET("/:standard/:level/:id/experience", h.GetExperienceByLevelHandler)
		v1.GET("/:standard/:level/:id/province", h.GetProvinceByLevelHandler)
		v1.GET("/:standard/:level/:id/education", h.GetEducationLevelByLevelHandler)
		v1.GET("/:standard/:level/:id/formality", h.GetFormalityByLevelHandler)
		v1.GET("/:standard/:level/:id/gender", h.GetGenderByLevelHandler)
		v1.GET("/:standard/:level/:id/vocational-education", h.GetVocationalEducationByLevelHandler)
		v1.GET("/:standard/:level/:id/work-modes", h.GetRemoteOnSiteHybridByLevelHandler)
		v1.GET("/:standard/:level/:id/job-type", h.GetJobTypeByLevelHandler)
		v1.GET("/occupation/:level/:id/skills", h.GetAllSkillsByOccupationLevelHandler)
		v1.GET("/occupation/:level/:id/employers", h.GetHiringEmployersByOccupationLevelHandler)

		// Crawler/ingestion pipeline (authenticated)
		ingestionRoutes := v1.Group("/crawler")
		ingestionRoutes.Use(auth.AuthRequired(verifier))
		{
			ingestionRoutes.POST("/runs", auth.RequireScope("crawler:runs"), h.StartCrawlerRunHandler)
			ingestionRoutes.POST("/runs/:id/complete", auth.RequireScope("crawler:complete"), h.CompleteCrawlerRunHandler)
			// batch-save answers only after ingestion has finished, which can take
			// longer than the server's write timeout, so that route is exempt.
			ingestionRoutes.POST("/jobs/batch-save", auth.RequireScope("crawler:batch-save"), liftWriteDeadline(), h.BatchSaveJobsHandler)
			ingestionRoutes.POST("/jobs/seen", auth.RequireScope("crawler:seen"), h.MarkListingsSeenHandler)
			ingestionRoutes.POST("/jobs/reconcile", auth.RequireScope("crawler:reconcile"), h.ReconcileStaleVacanciesHandler)
			ingestionRoutes.GET("/sources", auth.RequireScope("crawler:sources"), h.CrawlerListSourcesHandler)
		}

		sourceRoutes := v1.Group("/sources")
		sourceRoutes.Use(auth.AuthRequired(verifier))
		{
			sourceRoutes.GET("", auth.RequireScope("sources:read"), h.ListSourcesHandler)
			sourceRoutes.GET("/:id", auth.RequireScope("sources:read"), h.GetSourceByIDHandler)
			sourceRoutes.POST("", auth.RequireScope("sources:create"), h.CreateSourceHandler)
			sourceRoutes.PUT("/:id", auth.RequireScope("sources:update"), h.RenameSourceHandler)
			sourceRoutes.PATCH("/:id/status", auth.RequireScope("sources:update"), h.UpdateSourceStatusHandler)
			sourceRoutes.DELETE("/:id", auth.RequireScope("sources:delete"), h.DeleteSourceHandler)
		}

		// Flat lookup tables
		registerCRUD(v1, "/education-levels", "education-levels", verifier, crudHandlers{
			Create: h.CreateEducationLevelHandler, List: h.GetAllEducationLevelsHandler, Get: h.GetEducationLevelByIDHandler,
			Update: h.UpdateEducationLevelHandler, Delete: h.DeleteEducationLevelHandler,
		})

		registerCRUD(v1, "/formalities", "formalities", verifier, crudHandlers{
			Create: h.CreateFormalityHandler, List: h.GetAllFormalitiesHandler, Get: h.GetFormalityByIDHandler,
			Update: h.UpdateFormalityHandler, Delete: h.DeleteFormalityHandler,
		})

		registerCRUD(v1, "/genders", "genders", verifier, crudHandlers{
			Create: h.CreateGenderHandler, List: h.GetAllGendersHandler, Get: h.GetGenderByIDHandler,
			Update: h.UpdateGenderHandler, Delete: h.DeleteGenderHandler,
		})

		registerCRUD(v1, "/employment-sectors", "employment-sectors", verifier, crudHandlers{
			Create: h.CreateEmploymentSectorHandler, List: h.GetAllEmploymentSectorsHandler, Get: h.GetEmploymentSectorByIDHandler,
			Update: h.UpdateEmploymentSectorHandler, Delete: h.DeleteEmploymentSectorHandler,
		})

		registerCRUD(v1, "/vocational-educations", "vocational-educations", verifier, crudHandlers{
			Create: h.CreateVocationalEducationHandler, List: h.GetAllVocationalEducationsHandler, Get: h.GetVocationalEducationByIDHandler,
			Update: h.UpdateVocationalEducationHandler, Delete: h.DeleteVocationalEducationHandler,
		})

		registerCRUD(v1, "/experiences", "experiences", verifier, crudHandlers{
			Create: h.CreateExperienceHandler, List: h.GetAllExperiencesHandler, Get: h.GetExperienceByIDHandler,
			Update: h.UpdateExperienceHandler, Delete: h.DeleteExperienceHandler,
		})

		// Occupation hierarchy
		registerCRUD(v1, "/major-groups", "major-groups", verifier, crudHandlers{
			Create: h.CreateMajorGroupHandler, List: h.GetAllMajorGroupsHandler, Get: h.GetMajorGroupByIDHandler,
			Update: h.UpdateMajorGroupHandler, Delete: h.DeleteMajorGroupHandler,
		})
		v1.GET("/major-groups/:id/sub-major-groups", h.GetSubMajorGroupsByMajorGroupHandler)

		registerCRUD(v1, "/sub-major-groups", "sub-major-groups", verifier, crudHandlers{
			Create: h.CreateSubMajorGroupHandler, List: h.GetAllSubMajorGroupsHandler, Get: h.GetSubMajorGroupByIDHandler,
			Update: h.UpdateSubMajorGroupHandler, Delete: h.DeleteSubMajorGroupHandler,
		})
		v1.GET("/sub-major-groups/:id/minor-groups", h.GetMinorGroupsBySubMajorGroupHandler)

		registerCRUD(v1, "/minor-groups", "minor-groups", verifier, crudHandlers{
			Create: h.CreateMinorGroupHandler, List: h.GetAllMinorGroupsHandler, Get: h.GetMinorGroupByIDHandler,
			Update: h.UpdateMinorGroupHandler, Delete: h.DeleteMinorGroupHandler,
		})
		v1.GET("/minor-groups/:id/unit-groups", h.GetUnitGroupsByMinorGroupHandler)

		registerCRUD(v1, "/unit-groups", "unit-groups", verifier, crudHandlers{
			Create: h.CreateUnitGroupHandler, List: h.GetAllUnitGroupsHandler, Get: h.GetUnitGroupByIDHandler,
			Update: h.UpdateUnitGroupHandler, Delete: h.DeleteUnitGroupHandler,
		})
		v1.GET("/unit-groups/:id/occupation-groups", h.GetOccupationGroupsByUnitGroupHandler)

		registerCRUD(v1, "/occupation-groups", "occupation-groups", verifier, crudHandlers{
			Create: h.CreateOccupationGroupHandler, List: h.GetAllOccupationGroupsHandler, Get: h.GetOccupationGroupByIDHandler,
			Update: h.UpdateOccupationGroupHandler, Delete: h.DeleteOccupationGroupHandler,
		})

		v1.GET("/occupation/suggestions", auth.AuthRequired(verifier), auth.RequireScope("occupation-suggestions:read"), h.GetOccupationSuggestionsHandler)
		v1.DELETE("/occupation/suggestions/:id", auth.AuthRequired(verifier), auth.RequireScope("occupation-suggestions:delete"), h.RejectOccupationSuggestionHandler)

		// Industry hierarchy
		registerCRUD(v1, "/industry-sectors", "industry-sectors", verifier, crudHandlers{
			Create: h.CreateIndustrySectorHandler, List: h.GetAllIndustrySectorsHandler, Get: h.GetIndustrySectorByIDHandler,
			Update: h.UpdateIndustrySectorHandler, Delete: h.DeleteIndustrySectorHandler,
		})
		v1.GET("/industry-sectors/:id/industry-divisions", h.GetIndustryDivisionsByIndustrySectorHandler)

		registerCRUD(v1, "/industry-divisions", "industry-divisions", verifier, crudHandlers{
			Create: h.CreateIndustryDivisionHandler, List: h.GetAllIndustryDivisionsHandler, Get: h.GetIndustryDivisionByIDHandler,
			Update: h.UpdateIndustryDivisionHandler, Delete: h.DeleteIndustryDivisionHandler,
		})
		v1.GET("/industry-divisions/:id/industry-groups", h.GetIndustryGroupsByIndustryDivisionHandler)

		registerCRUD(v1, "/industry-groups", "industry-groups", verifier, crudHandlers{
			Create: h.CreateIndustryGroupHandler, List: h.GetAllIndustryGroupsHandler, Get: h.GetIndustryGroupByIDHandler,
			Update: h.UpdateIndustryGroupHandler, Delete: h.DeleteIndustryGroupHandler,
		})
		v1.GET("/industry-groups/:id/industry-classes", h.GetIndustryClassesByIndustryGroupHandler)

		registerCRUD(v1, "/industry-classes", "industry-classes", verifier, crudHandlers{
			Create: h.CreateIndustryClassHandler, List: h.GetAllIndustryClassesHandler, Get: h.GetIndustryClassByIDHandler,
			Update: h.UpdateIndustryClassHandler, Delete: h.DeleteIndustryClassHandler,
		})
		v1.GET("/industry-classes/:id/industry-subclasses", h.GetIndustrySubclassesByIndustryClassHandler)

		registerCRUD(v1, "/industry-sub-classes", "industry-sub-classes", verifier, crudHandlers{
			Create: h.CreateIndustrySubclassHandler, List: h.GetAllIndustrySubclassesHandler, Get: h.GetIndustrySubclassByIDHandler,
			Update: h.UpdateIndustrySubclassHandler, Delete: h.DeleteIndustrySubclassHandler,
		})
	}
}
