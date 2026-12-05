package routing

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"sync"

	"github.com/IvanLobanok/evnavigation/internal/models/route"
	"github.com/IvanLobanok/evnavigation/internal/models/station"
)

// Допуск на различие геодезических моделей у провайдера и планировщика.
const straightLineSlack = 0.97

func stationPoint(st station.ChargingStation) route.RoutePoint {
	return route.RoutePoint{Lat: st.Latitude, Lon: st.Longitude}
}

type stationVisitor func(station.ChargingStation, *RouteAnalysis) (done bool, err error)

// searchStations обходит точки поиска по порядку и передаёт достижимые станции в visit.
// visit возвращает true, как только найдено продолжение до финиша.
func (p *routeSearch) searchStations(ctx context.Context, from route.RoutePoint, analysis *RouteAnalysis, charge float64, visit stationVisitor) (bool, error) {
	cfg := p.service.config
	kwhPerKm := p.ev.AvgConsumptionKwh100km / 100
	kmBefore := func(percent float64) float64 {
		availableKwh := (max(0, charge-percent) / 100) * p.ev.BatteryCapacityKwh
		return min(analysis.TotalDistanceKm, availableKwh/kwhPerKm)
	}
	criticalKm := kmBefore(cfg.CriticalChargePercent)
	reachableKm := kmBefore(cfg.MinArrivalPercent)
	stepKm := min(cfg.LookbackStepKm, cfg.SearchRadiusMeters/1000)
	tried := maps.Clone(p.used)
	foundAny := false
	connectors := []string{p.ev.ConnectorType}

	check := func(km float64) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		point := analysis.pointAt(km)
		// Запас в LIMIT даёт место новым станциям, даже если база сначала вернёт уже проверенные.
		limit := cfg.MaxStationCandidates + len(tried)
		found, err := p.service.stationFinder.GetAvailableNearbyStations(ctx, point.Lat, point.Lon, cfg.SearchRadiusMeters, connectors, limit)
		if err != nil {
			return false, fmt.Errorf("find stations: %w", err)
		}

		fresh := make([]station.ChargingStation, 0, min(len(found), cfg.MaxStationCandidates))
		for _, st := range found {
			if _, seen := tried[st.ID]; seen {
				continue
			}
			tried[st.ID] = struct{}{}
			fresh = append(fresh, st)
			if len(fresh) == cfg.MaxStationCandidates {
				break
			}
		}
		foundAny = foundAny || len(fresh) > 0
		return p.tryStations(ctx, from, fresh, charge, visit)
	}

	scan := func(start, end float64) (bool, error) {
		// Расстояния считаются вдоль маршрута. Последняя точка входит в поиск даже при неполном шаге.
		for km := start; ; {
			done, err := check(km)
			if done || err != nil || km == end {
				return done, err
			}
			next := min(km+stepKm, end)
			if end < km {
				next = max(km-stepKm, end)
			}
			if next == km {
				return false, errors.New("station search step is too small for route distance")
			}
			km = next
		}
	}

	done, err := scan(criticalKm, max(0, criticalKm-cfg.MaxLookbackKm))
	if !done && err == nil && reachableKm > criticalKm {
		// При низком старте criticalKm равен нулю. Проверяем и участок впереди,
		// где заряда всё ещё хватает, чтобы приехать на станцию с нужным резервом.
		_, err = scan(min(criticalKm+stepKm, reachableKm), reachableKm)
	}
	return foundAny, err
}

func (a *RouteAnalysis) pointAt(km float64) route.RoutePoint {
	i := sort.Search(len(a.Points), func(i int) bool {
		return a.Points[i].CumulativeDistanceKm >= km
	})
	end := a.Points[i]
	if i == 0 || end.CumulativeDistanceKm == km {
		return end.Point
	}
	start := a.Points[i-1]
	fraction := (km - start.CumulativeDistanceKm) / (end.CumulativeDistanceKm - start.CumulativeDistanceKm)
	longitudeDelta := math.Remainder(end.Point.Lon-start.Point.Lon, 360)
	return route.RoutePoint{
		Lat: start.Point.Lat + fraction*(end.Point.Lat-start.Point.Lat),
		Lon: math.Remainder(start.Point.Lon+fraction*longitudeDelta, 360),
	}
}

func (p *routeSearch) tryStations(ctx context.Context, from route.RoutePoint, candidates []station.ChargingStation, charge float64, visit stationVisitor) (bool, error) {
	reserveKwh := (p.service.config.MinArrivalPercent / 100) * p.ev.BatteryCapacityKwh
	startKwh := (charge / 100) * p.ev.BatteryCapacityKwh
	kwhPerKm := p.ev.AvgConsumptionKwh100km / 100
	viable := make([]station.ChargingStation, 0, len(candidates))
	for _, st := range candidates {
		minKm := greatCircleKm(from, stationPoint(st)) * straightLineSlack
		if startKwh-minKm*kwhPerKm >= reserveKwh {
			viable = append(viable, st)
		}
	}

	check := func(ctx context.Context, st station.ChargingStation) (leg *RouteAnalysis, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("check station %d: panic: %v", st.ID, r)
			}
		}()
		return p.service.analyzeRoute(ctx, from, stationPoint(st), p.ev, charge)
	}
	useIfReachable := func(st station.ChargingStation, leg *RouteAnalysis) (bool, error) {
		if leg.arrivalKwh < reserveKwh {
			return false, nil
		}
		return visit(st, leg)
	}
	parallelism := cap(p.background) + 1
	for len(viable) > 0 {
		batchSize := min(parallelism, len(viable))
		batch := viable[:batchSize]
		viable = viable[batchSize:]
		if len(batch) > 1 {
			done, err := p.tryStationBatch(ctx, batch, check, useIfReachable)
			if done || err != nil {
				return done, err
			}
			continue
		}
		leg, err := check(ctx, batch[0])
		if err != nil {
			return false, err
		}
		done, err := useIfReachable(batch[0], leg)
		if done || err != nil {
			return done, err
		}
	}
	return false, nil
}

// Подъезды строятся параллельно, продолжения проверяются в порядке кандидатов.
// После успешного продолжения остальные проверки подъезда отменяются.
func (p *routeSearch) tryStationBatch(ctx context.Context, stations []station.ChargingStation, check func(context.Context, station.ChargingStation) (*RouteAnalysis, error), visit stationVisitor) (bool, error) {
	checkCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	type result struct {
		leg *RouteAnalysis
		err error
	}
	results := make([]chan result, len(stations))
	for i := 1; i < len(stations); i++ {
		select {
		case p.background <- struct{}{}:
			out := make(chan result, 1)
			results[i] = out
			wg.Go(func() {
				defer func() { <-p.background }()
				leg, err := check(checkCtx, stations[i])
				out <- result{leg: leg, err: err}
			})
		default:
			// Если фоновые слоты заняты внешней веткой, проверим станцию в её очередь.
		}
	}
	for i, st := range stations {
		var res result
		if out := results[i]; out != nil {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case res = <-out:
			}
		} else {
			res.leg, res.err = check(ctx, st)
		}
		if res.err != nil {
			return false, res.err
		}
		done, err := visit(st, res.leg)
		if done || err != nil {
			return done, err
		}
	}
	return false, nil
}
