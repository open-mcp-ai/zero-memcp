package wordgraph

import "math"

// 单独抽出这两个函数，是为了让「idf 用 log1p 还是 math.Log」这类
// 细节集中在一处。散落在调用点的数学函数最难保持一致。

func log1p(x float64) float64 { return math.Log1p(x) }

func sqrt(x float64) float64 { return math.Sqrt(x) }
