package route

import (
	"context"
)

type RoutePoint struct {
	Lat float64
	Lon float64
}

type RouteSegment struct {
	From           RoutePoint
	To             RoutePoint
	DistanceMeters float64
}

type RouteProvider interface {
	// BuildRoute возвращает последовательные сегменты от from до to с длинами в метрах.
	// Для совпадающих точек допустим пустой маршрут.
	BuildRoute(ctx context.Context, from, to RoutePoint) ([]RouteSegment, error)
}
