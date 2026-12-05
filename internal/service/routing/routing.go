package routing

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/IvanLobanok/evnavigation/internal/models/evmodel"
	"github.com/IvanLobanok/evnavigation/internal/models/route"
	"github.com/IvanLobanok/evnavigation/internal/models/station"
)

var (
	ErrNoStationNearby    = errors.New("no compatible station in lookback zone")
	ErrStationUnreachable = errors.New("no station reachable with remaining charge")
	ErrTooManyStops       = errors.New("route requires too many charging stops")
)

// StationFinder - интерфейс для поиска зарядных станций (изолирует базу данных / репозиторий).
// Возвращает работающие станции с хотя бы одним из preferredConnectors, ближайшие первыми, не больше limit штук.
type StationFinder interface {
	GetAvailableNearbyStations(ctx context.Context, lat, lon, radiusMeters float64, preferredConnectors []string, limit int) ([]station.ChargingStation, error)
}

// Config содержит все константы и параметры для симуляции и построения маршрута.
type Config struct {
	CriticalChargePercent float64 // Порог, ниже которого батарея считается критической (напр. 15%)
	MinArrivalPercent     float64 // Минимально допустимый остаток батареи при прибытии на станцию (напр. 5%)
	TargetChargePercent   float64 // Целевой уровень заряда после подзарядки на станции (напр. 80%)
	SearchRadiusMeters    float64 // Радиус поиска зарядных станций вокруг точки (напр. 5000м)
	MaxStops              int     // Максимальное количество остановок на маршруте (защита от бесконечного цикла)
	MaxStationCandidates  int     // Максимальное число новых кандидатов на одну точку поиска
	LookbackStepKm        float64 // Максимальный шаг сканирования маршрута при поиске станции
	MaxLookbackKm         float64 // Максимальная глубина отката назад в км

	// CandidateParallelism ограничивает число параллельных проверок подъезда.
	// Значения 0 и 1 включают последовательную проверку. Порядок перебора маршрутов одинаковый.
	CandidateParallelism int
}

// RouteService реализует бизнес-логику построения и симуляции электромобильных маршрутов.
type RouteService struct {
	routeProvider route.RouteProvider
	stationFinder StationFinder
	config        Config
}

// NewService создает новый экземпляр RouteService.
func NewService(routeProvider route.RouteProvider, stationFinder StationFinder, c Config) (*RouteService, error) {
	if !finite(c.TargetChargePercent) || c.TargetChargePercent <= 0 || c.TargetChargePercent >= 100 {
		return nil, errors.New("target charge must be in (0, 100)")
	}
	if !finite(c.CriticalChargePercent) || c.CriticalChargePercent <= 0 || c.CriticalChargePercent >= c.TargetChargePercent {
		return nil, errors.New("critical charge must be positive and below target charge")
	}
	if !finite(c.MinArrivalPercent) || c.MinArrivalPercent < 0 || c.MinArrivalPercent >= c.CriticalChargePercent {
		return nil, errors.New("min arrival must be non-negative and below critical charge")
	}
	if !finite(c.SearchRadiusMeters) || c.SearchRadiusMeters <= 0 {
		return nil, errors.New("station search radius must be positive and finite")
	}
	if !finite(c.LookbackStepKm) || c.LookbackStepKm <= 0 {
		return nil, errors.New("station search step must be positive and finite")
	}
	if !finite(c.MaxLookbackKm) || c.MaxLookbackKm < 0 {
		return nil, errors.New("max lookback distance must be non-negative and finite")
	}
	if c.MaxStops <= 0 || c.MaxStationCandidates <= 0 {
		return nil, errors.New("max stops and candidates must be positive")
	}
	if c.CandidateParallelism < 0 {
		return nil, errors.New("candidate parallelism must not be negative")
	}
	return &RouteService{
		routeProvider: routeProvider,
		stationFinder: stationFinder,
		config:        c,
	}, nil
}

// PointAnalysis хранит детальный отчет о состоянии машины в конкретной точке маршрута.
type PointAnalysis struct {
	Point                   route.RoutePoint
	CumulativeDistanceKm    float64 // Пройденное расстояние от начала текущего лега
	RemainingBatteryKwh     float64 // Остаток энергии в кВт·ч
	RemainingBatteryPercent float64 // Остаток энергии в процентах
	IsCritical              bool    // Флаг: уровень заряда упал ниже критического
}

// RouteAnalysis содержит результаты симуляции для одного непрерывного отрезка пути (лега).
type RouteAnalysis struct {
	Points               []PointAnalysis
	TotalDistanceKm      float64
	ReachesDestination   bool  // Флаг: удалось ли доехать до конца отрезка без остановок
	CriticalPointIndexes []int // Индекс первой точки в Points с критическим зарядом

	arrivalKwh float64 // Остаток до ограничения нулём для проверки достижимости.
}

// last возвращает последнюю проанализированную точку текущего отрезка.
func (a *RouteAnalysis) last() PointAnalysis {
	return a.Points[len(a.Points)-1]
}

// ChargeStop описывает информацию об остановке на зарядной станции.
type ChargeStop struct {
	Station        station.ChargingStation
	ArrivalPercent float64 // Процент заряда при прибытии на станцию
	DepartPercent  float64 // Процент заряда при отправлении со станции
}

// RoutePlan представляет итоговый план поездки, включая все отрезки пути и запланированные остановки.
type RoutePlan struct {
	Legs            []*RouteAnalysis
	Stops           []ChargeStop
	TotalDistanceKm float64
}

// PlanRoute строит маршрут, проверяя продолжение пути перед выбором зарядной остановки.
func (s *RouteService) PlanRoute(ctx context.Context, from, to route.RoutePoint, ev evmodel.EVModel, startPercent float64) (*RoutePlan, error) {
	parallelism := min(max(1, s.config.CandidateParallelism), s.config.MaxStationCandidates)
	search := routeSearch{
		service:    s,
		to:         to,
		ev:         ev,
		used:       make(map[int64]struct{}),
		background: make(chan struct{}, parallelism-1),
	}
	return search.planRoute(ctx, from, startPercent)
}

type routeSearch struct {
	service    *RouteService
	to         route.RoutePoint
	ev         evmodel.EVModel
	used       map[int64]struct{} // Только станции на текущей ветке поиска.
	background chan struct{}      // Один слот выделен текущей ветке, остальные общие для фоновых проверок.
}

func (p *routeSearch) planRoute(ctx context.Context, from route.RoutePoint, charge float64) (*RoutePlan, error) {
	analysis, err := p.service.analyzeRoute(ctx, from, p.to, p.ev, charge)
	if err != nil {
		return nil, err
	}
	if analysis.ReachesDestination {
		return &RoutePlan{Legs: []*RouteAnalysis{analysis}, TotalDistanceKm: analysis.TotalDistanceKm}, nil
	}
	if len(p.used) >= p.service.config.MaxStops {
		return &RoutePlan{}, ErrTooManyStops
	}

	var best *RoutePlan
	var bestErr error
	targetCharge := p.service.config.TargetChargePercent
	found, err := p.searchStations(ctx, from, analysis, charge, func(st station.ChargingStation, leg *RouteAnalysis) (bool, error) {
		p.used[st.ID] = struct{}{}
		rest, restErr := p.planRoute(ctx, stationPoint(st), targetCharge)
		delete(p.used, st.ID)
		if rest == nil {
			return false, restErr
		}
		// При равном числе остановок сохраняем первую ветку в порядке поиска.
		if restErr != nil && best != nil && len(rest.Stops)+1 <= len(best.Stops) {
			return false, nil
		}
		stop := ChargeStop{
			Station:        st,
			ArrivalPercent: leg.last().RemainingBatteryPercent,
			DepartPercent:  targetCharge,
		}
		best = &RoutePlan{
			Legs:            append([]*RouteAnalysis{leg}, rest.Legs...),
			Stops:           append([]ChargeStop{stop}, rest.Stops...),
			TotalDistanceKm: leg.TotalDistanceKm + rest.TotalDistanceKm,
		}
		bestErr = restErr
		return restErr == nil, nil
	})
	if err != nil {
		return nil, err
	}
	if best != nil {
		return best, bestErr
	}
	if found {
		return &RoutePlan{}, ErrStationUnreachable
	}
	return &RoutePlan{}, ErrNoStationNearby
}

// analyzeRoute выполняет посегментную физическую симуляцию расхода энергии электромобиля.
// Вычисляет остаток заряда в каждой точке и выявляет критические участки, где требуется подзарядка.
func (s *RouteService) analyzeRoute(ctx context.Context, from, to route.RoutePoint, evModel evmodel.EVModel, currentBatteryPercent float64) (*RouteAnalysis, error) {
	if !finite(evModel.BatteryCapacityKwh) || evModel.BatteryCapacityKwh <= 0 {
		return nil, fmt.Errorf("invalid battery capacity: %v", evModel.BatteryCapacityKwh)
	}
	kwhPerKm := evModel.AvgConsumptionKwh100km / 100
	if !finite(kwhPerKm) || kwhPerKm <= 0 {
		return nil, fmt.Errorf("invalid energy consumption: %v", evModel.AvgConsumptionKwh100km)
	}
	if !finite(currentBatteryPercent) || currentBatteryPercent < 0 || currentBatteryPercent > 100 {
		return nil, fmt.Errorf("invalid battery percent: %v", currentBatteryPercent)
	}
	if !validPoint(from) || !validPoint(to) {
		return nil, errors.New("invalid route coordinates")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	segments, err := s.routeProvider.BuildRoute(ctx, from, to)
	if err != nil {
		return nil, fmt.Errorf("failed to build route: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(segments) == 0 && from != to {
		return nil, errors.New("invalid provider route: no segments between distinct points")
	}

	// Redis округляет координаты ключа до четырёх знаков. Смещение до 25 м
	// на концах маршрута допускает попадания в кэш и привязку к дороге.
	const endpointToleranceKm = 0.025
	if len(segments) > 0 && (greatCircleKm(from, segments[0].From) > endpointToleranceKm ||
		greatCircleKm(segments[len(segments)-1].To, to) > endpointToleranceKm) {
		return nil, errors.New("invalid provider route: endpoints differ from request")
	}

	analysis := &RouteAnalysis{
		Points:               make([]PointAnalysis, 0, len(segments)+1),
		ReachesDestination:   true,
		CriticalPointIndexes: make([]int, 0),
	}

	startKwh := (currentBatteryPercent / 100) * evModel.BatteryCapacityKwh
	criticalKwh := (s.config.CriticalChargePercent / 100) * evModel.BatteryCapacityKwh
	totalKm := 0.0

	// addPoint фиксирует состояние машины в конце каждого сегмента пути
	addPoint := func(p route.RoutePoint) {
		remainingKwh := math.Max(0, analysis.arrivalKwh)
		percent := (remainingKwh / evModel.BatteryCapacityKwh) * 100
		isCritical := remainingKwh <= criticalKwh

		if isCritical && analysis.ReachesDestination {
			analysis.ReachesDestination = false
			analysis.CriticalPointIndexes = append(analysis.CriticalPointIndexes, len(analysis.Points))
		}

		analysis.Points = append(analysis.Points, PointAnalysis{
			Point:                   p,
			CumulativeDistanceKm:    totalKm,
			RemainingBatteryKwh:     remainingKwh,
			RemainingBatteryPercent: percent,
			IsCritical:              isCritical,
		})
	}

	analysis.arrivalKwh = startKwh
	addPoint(from)

	for i, seg := range segments {
		segKm := seg.DistanceMeters / 1000.0
		if !validPoint(seg.From) || !validPoint(seg.To) || !finite(seg.DistanceMeters) || seg.DistanceMeters < 0 {
			return nil, fmt.Errorf("invalid provider route: invalid coordinates or distance at segment %d", i)
		}
		if i > 0 && greatCircleKm(segments[i-1].To, seg.From) > 0.001 {
			return nil, fmt.Errorf("invalid provider route: gap before segment %d", i)
		}
		if segKm < greatCircleKm(seg.From, seg.To)*straightLineSlack {
			return nil, fmt.Errorf("invalid provider route: segment %d is shorter than its geometry", i)
		}
		totalKm += segKm
		analysis.arrivalKwh = startKwh - totalKm*kwhPerKm
		if !finite(totalKm) || !finite(analysis.arrivalKwh) {
			return nil, errors.New("invalid provider route: distance or energy overflow")
		}
		addPoint(seg.To)
	}
	if totalKm == 0 {
		if from != to {
			return nil, errors.New("invalid provider route: zero distance between distinct points")
		}
		analysis.ReachesDestination = true
	}

	analysis.TotalDistanceKm = totalKm
	return analysis, nil
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func validPoint(p route.RoutePoint) bool {
	return p.Lat >= -90 && p.Lat <= 90 && p.Lon >= -180 && p.Lon <= 180
}

// greatCircleKm - расстояние по большому кругу между точками (формула гаверсинусов).
func greatCircleKm(a, b route.RoutePoint) float64 {
	const earthRadiusKm = 6371.0
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat := rad(b.Lat - a.Lat)
	dLon := rad(b.Lon - a.Lon)
	h := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rad(a.Lat))*math.Cos(rad(b.Lat))*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * earthRadiusKm * math.Asin(math.Min(1, math.Sqrt(h)))
}
