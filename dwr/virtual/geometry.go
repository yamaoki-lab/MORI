package virtual

import "math"

func (v Vector3) add(w Vector3) Vector3   { return Vector3{v.X + w.X, v.Y + w.Y, v.Z + w.Z} }
func (v Vector3) sub(w Vector3) Vector3   { return Vector3{v.X - w.X, v.Y - w.Y, v.Z - w.Z} }
func (v Vector3) scale(s float64) Vector3 { return Vector3{v.X * s, v.Y * s, v.Z * s} }

func (q Quaternion) mul(r Quaternion) Quaternion {
	return Quaternion{
		q.W*r.X + q.X*r.W + q.Y*r.Z - q.Z*r.Y,
		q.W*r.Y - q.X*r.Z + q.Y*r.W + q.Z*r.X,
		q.W*r.Z + q.X*r.Y - q.Y*r.X + q.Z*r.W,
		q.W*r.W - q.X*r.X - q.Y*r.Y - q.Z*r.Z,
	}
}

func (q Quaternion) inverse() Quaternion { return Quaternion{-q.X, -q.Y, -q.Z, q.W} }

func (q Quaternion) rotate(v Vector3) Vector3 {
	r := q.mul(Quaternion{X: v.X, Y: v.Y, Z: v.Z}).mul(q.inverse())
	return Vector3{r.X, r.Y, r.Z}
}

// attitude は, 固有 YXZ 順で, 右旋回, 機首上げ, 右側を下げる向きを正とする.
func attitude(yaw, pitch, roll float64) Quaternion {
	sy, cy := math.Sincos(-yaw / 2)
	sp, cp := math.Sincos(-pitch / 2)
	sr, cr := math.Sincos(roll / 2)
	return (Quaternion{Y: sy, W: cy}).mul(Quaternion{X: sp, W: cp}).mul(Quaternion{Z: sr, W: cr})
}

// angularVelocity は, 2 つの姿勢の間の空間軸での平均角速度を返す.
func angularVelocity(from, to Quaternion, dt float64) Vector3 {
	q := to.mul(from.inverse())
	if q.W < 0 {
		q = Quaternion{-q.X, -q.Y, -q.Z, -q.W}
	}
	n := math.Sqrt(q.X*q.X + q.Y*q.Y + q.Z*q.Z)
	if n == 0 {
		return Vector3{}
	}
	return (Vector3{q.X, q.Y, q.Z}).scale(2 * math.Atan2(n, q.W) / (dt * n))
}
