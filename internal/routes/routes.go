package routes

import (
	"net/http"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/handlers"
	"event-ticketing-system/internal/kafka"
	"event-ticketing-system/internal/middleware"
	"event-ticketing-system/internal/queue"
	"event-ticketing-system/internal/repository"
	"event-ticketing-system/internal/services"
	"event-ticketing-system/internal/websocket"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

// SetupRoutes configures all API routes and returns the Gin engine.
func SetupRoutes(
	cfg *config.Config,
	redisClient *redis.Client,
	hub *websocket.Hub,
	q *queue.Queue,
) *gin.Engine {
	gin.SetMode(cfg.Server.GinMode)
	router := gin.New()
	// Render runs behind Cloudflare, which sets CF-Connecting-IP to the real client IP and
	// overwrites any client-sent value. X-Forwarded-For alone can be forged to dodge rate limits.
	router.TrustedPlatform = gin.PlatformCloudflare
	router.Use(gin.Recovery())
	router.Use(func(c *gin.Context) {
		// The frontend calls this API from another origin. Any origin is safe: auth is a bearer
		// token the page attaches itself, never a cookie the browser would send on its own.
		h := c.Writer.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		if c.Request.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key")
			h.Set("Access-Control-Max-Age", "600")
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	})
	router.Use(func(c *gin.Context) {
		// Cap request bodies at 1 MB so one huge upload can't exhaust the server's memory.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
		c.Next()
	})
	router.Use(middleware.RequestID())
	router.Use(middleware.AccessLog())

	router.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "healthy"})
	})
	router.GET("/metrics", handlers.ServePrometheusMetrics)

	swaggerHandler := handlers.NewSwaggerHandler()
	router.GET("/docs", swaggerHandler.ServeSwaggerUI)
	router.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))

	userRepo := repository.NewUserRepository()
	venueRepo := repository.NewVenueRepository()
	eventRepo := repository.NewEventRepository()
	seatRepo := repository.NewSeatRepository()
	bookingRepo := repository.NewBookingRepository()

	var bookingQueue *queue.Queue
	if q.Enabled() {
		bookingQueue = q
	}
	expiryQueue := queue.NewExpiryQueue(redisClient)

	authService := services.NewAuthService(userRepo, cfg)
	venueService := services.NewVenueService(venueRepo)
	eventService := services.NewEventService(eventRepo, venueRepo, seatRepo, redisClient, cfg)
	paymentService := services.NewPaymentService(cfg)
	bookingService := services.NewBookingService(bookingRepo, cfg, expiryQueue, paymentService)

	waitingRoom := services.NewWaitingRoomService(redisClient, eventService.GetEventByID)

	bookingService.SetCacheInvalidator(eventService.InvalidateEventCache)
	bookingService.SetEndPass(waitingRoom.EndPass)
	kafkaProducer, err := kafka.NewProducer(cfg)
	if err == nil && kafkaProducer.Enabled() {
		bookingService.SetEventPublisher(services.NewKafkaEventPublisher(kafkaProducer))
	} else {
		bookingService.SetEventPublisher(services.NewHubEventPublisher(hub))
	}

	authHandler := handlers.NewAuthHandler(authService)
	venueHandler := handlers.NewVenueHandler(venueService)
	eventHandler := handlers.NewEventHandler(eventService)
	bookingHandler := handlers.NewBookingHandler(bookingService, bookingQueue, cfg.Razorpay)
	waitlistHandler := handlers.NewWaitlistHandler(services.NewWaitlistService(repository.NewWaitlistRepository()))
	waitingRoomHandler := handlers.NewWaitingRoomHandler(waitingRoom, eventService)
	assistantHandler := handlers.NewAssistantHandler(services.NewAssistantService(cfg, eventService, bookingService))
	wsHandler := handlers.NewWebSocketHandler(hub)

	authMiddleware := middleware.NewAuthMiddleware(cfg)
	rateLimiter := middleware.NewRateLimiter(redisClient, cfg)
	idempotencyMiddleware := middleware.NewIdempotencyMiddleware(redisClient, cfg)

	// /api/v1 is the current version. The unversioned /api serves the same routes as a
	// deprecated alias, so older clients keep working; both share the same rate-limit budgets.
	deprecatedAlias := func(c *gin.Context) {
		c.Header("Deprecation", "true")
		c.Header("Link", `</api/v1>; rel="successor-version"`)
		c.Next()
	}
	for _, prefix := range []string{"/api/v1", "/api"} {
		api := router.Group(prefix)
		if prefix == "/api" {
			api.Use(deprecatedAlias)
		}

		auth := api.Group("/auth")
		// 20 login/sign-up attempts per IP per minute makes password guessing useless, and each
		// attempt costs a bcrypt hash, which a 0.1-CPU server can't afford in bulk.
		auth.Use(rateLimiter.PerIP("auth", 20, time.Minute))
		auth.POST("/register", authHandler.Register)
		auth.POST("/login", authHandler.Login)
		auth.POST("/google", authHandler.GoogleLogin)

		api.GET("/events", rateLimiter.SimpleRateLimit(), eventHandler.ListEvents)
		api.GET("/events/:id", rateLimiter.SimpleRateLimit(), eventHandler.GetEvent)
		// Public, but a buyer who just changed a seat is sent to the primary, so it has to know who is asking.
		api.GET("/events/:id/seats", rateLimiter.SimpleRateLimit(), authMiddleware.OptionalAuth(), eventHandler.GetEventSeats)

		// Called by Razorpay, not a user: authenticated by its signature instead of a token.
		api.POST("/webhooks/razorpay", bookingHandler.RazorpayWebhook)

		protected := api.Group("")
		protected.Use(authMiddleware.RequireAuth())
		protected.Use(rateLimiter.SimpleRateLimit())

		protected.GET("/auth/me", authHandler.GetMe)

		admin := protected.Group("/admin")
		admin.Use(authMiddleware.RequireAdmin())
		admin.GET("/users", authHandler.ListUsers)
		admin.POST("/users/:id/promote", authHandler.PromoteToAdmin)
		admin.POST("/users/:id/demote", authHandler.DemoteToUser)
		admin.GET("/queue-metrics", bookingHandler.GetQueueMetrics)

		venues := protected.Group("/venues")
		venues.Use(authMiddleware.RequireAdmin())
		venues.POST("", venueHandler.CreateVenue)
		venues.GET("", venueHandler.ListVenues)
		venues.GET("/:id", venueHandler.GetVenue)

		events := protected.Group("/events")
		events.POST("", authMiddleware.RequireAdmin(), eventHandler.CreateEvent)
		events.DELETE("/:id", authMiddleware.RequireAdmin(), eventHandler.DeleteEvent)
		events.GET("/:id/waitlist", waitlistHandler.Status)
		events.POST("/:id/waitlist", waitlistHandler.Join)
		events.DELETE("/:id/waitlist", waitlistHandler.Leave)
		events.POST("/:id/waiting-room", waitingRoomHandler.CheckIn)
		events.DELETE("/:id/waiting-room", waitingRoomHandler.Leave)
		events.PUT("/:id/waiting-room", authMiddleware.RequireAdmin(), waitingRoomHandler.SetSize)

		bookings := protected.Group("/bookings")
		admission := rateLimiter.EventAdmissionControl(
			cfg.Booking.AdmissionEventLimit,
			cfg.Booking.AdmissionClientLimit,
			cfg.Booking.AdmissionWindow(),
		)
		requirePass := middleware.RequirePass(waitingRoom.MayReserve)
		bookings.POST("/reserve", admission, requirePass, bookingHandler.ReserveSeats)
		bookings.POST("/purchase", idempotencyMiddleware.IdempotencyKey(), bookingHandler.PurchaseBooking)
		bookings.GET("/my-bookings", bookingHandler.GetMyBookings)
		bookings.GET("/job/:job_id", bookingHandler.GetJobStatus)
		bookings.POST("/:id/payment", bookingHandler.StartPayment)
		bookings.GET("/:id", bookingHandler.GetBooking)
		bookings.DELETE("/:id", bookingHandler.CancelBooking)

		// The AI's free tier is small and shared by everyone, and a message takes about 3 calls to it.
		protected.POST("/assistant/chat",
			rateLimiter.PerIP("assistant-minute", 5, time.Minute),
			rateLimiter.PerIP("assistant-day", 50, 24*time.Hour),
			assistantHandler.Chat)

		// Public: browsers can't send auth headers on WebSockets, and it only streams
		// seat status, which GET /events/:id/seats already serves without auth.
		// Browsers connect here directly (not via Vercel), so this is a real per-visitor limit.
		api.GET("/ws", rateLimiter.PerIP("ws", 30, time.Minute), wsHandler.HandleWebSocket)
	}

	return router
}
