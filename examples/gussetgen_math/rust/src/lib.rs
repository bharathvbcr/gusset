//! 4-method port of `examples/uniffi_bindgen_go` using `#[gusset::service]` and `gussetgen`.
//! Zero hand-written codecs, opcodes, or C ABI init glue.

#[gusset_core::service(crate = gusset_core)]
pub mod math_service {
    use gusset_core::JobContext;
    use std::sync::atomic::{AtomicI64, Ordering};
    use std::time::{Duration, Instant};

    static OPERATIONS_COUNTER: AtomicI64 = AtomicI64::new(0);

    pub enum MathOp {
        Add,
        Subtract,
        Multiply,
        Divide,
        Sqrt,
        Power,
    }
    pub struct CalculateRequest {
        pub op: MathOp,
        pub a: f64,
        pub b: f64,
    }
    pub struct CalculateResponse {
        pub result: f64,
        pub operations_total: i64,
    }
    pub struct TextTransformRequest {
        pub text: String,
        pub to_uppercase: bool,
        pub reverse: bool,
    }
    pub struct TextTransformResponse {
        pub transformed: String,
        pub length: i32,
    }
    pub struct SlowJobResponse {
        pub elapsed_ms: i64,
        pub status: String,
    }

    pub enum MathError {
        UnknownOp(String),
        DivisionByZero(String),
        NegativeRoot(String),
    }

    pub fn calculate(req: CalculateRequest) -> Result<CalculateResponse, MathError> {
        let result = match req.op {
            MathOp::Add => req.a + req.b,
            MathOp::Subtract => req.a - req.b,
            MathOp::Multiply => req.a * req.b,
            MathOp::Divide if req.b == 0.0 => {
                return Err(MathError::DivisionByZero("division by zero".into()));
            }
            MathOp::Divide => req.a / req.b,
            MathOp::Sqrt if req.a < 0.0 => {
                return Err(MathError::NegativeRoot(
                    "cannot compute square root of negative number".into(),
                ));
            }
            MathOp::Sqrt => req.a.sqrt(),
            MathOp::Power => {
                return Err(MathError::UnknownOp("unsupported operation: Power".into()));
            }
        };
        let total = OPERATIONS_COUNTER.fetch_add(1, Ordering::Relaxed) + 1;
        Ok(CalculateResponse {
            result,
            operations_total: total,
        })
    }

    pub fn transform_text(req: TextTransformRequest) -> TextTransformResponse {
        let mut s = req.text;
        if req.to_uppercase {
            s = s.to_uppercase();
        }
        if req.reverse {
            s = s.chars().rev().collect();
        }
        let length = s.len() as i32;
        TextTransformResponse {
            transformed: s,
            length,
        }
    }

    pub fn execute_slow_job(ctx: &JobContext, delay_ms: i32) -> Result<SlowJobResponse, String> {
        let start = Instant::now();
        let total = Duration::from_millis(delay_ms.max(0) as u64);
        while start.elapsed() < total {
            ctx.check()?;
            std::thread::sleep(Duration::from_millis(10));
        }
        Ok(SlowJobResponse {
            elapsed_ms: start.elapsed().as_millis() as i64,
            status: "completed".into(),
        })
    }

    pub fn trigger_panic() {
        panic!("gussetgen math service: deliberate panic to verify Gusset panic firewall");
    }
}
