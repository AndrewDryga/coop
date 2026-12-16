//! Coalesce worker notifications while the window is drawing. No worker
//! touches GPUI or waits for a render. A maintenance deadline still runs.
use std::sync::{Arc, Mutex, Weak};
use std::task::{Poll, Waker};

static WINDOWS: Mutex<Vec<Weak<Changes>>> = Mutex::new(Vec::new());

#[derive(Default)]
pub struct Changes(Mutex<(bool, Option<Waker>)>);

pub fn wake() {
    let mut ready = Vec::new();
    WINDOWS.lock().unwrap_or_else(|e| e.into_inner()).retain(|window| {
        let Some(window) = window.upgrade() else { return false };
        let mut state = window.0.lock().unwrap_or_else(|e| e.into_inner());
        state.0 = true;
        if let Some(w) = state.1.take() {
            ready.push(w);
        }
        true
    });
    for w in ready {
        w.wake();
    }
}

impl Changes {
    pub fn listen() -> Arc<Self> {
        let this = Arc::new(Self::default());
        WINDOWS.lock().unwrap_or_else(|e| e.into_inner()).push(Arc::downgrade(&this));
        this
    }
    pub fn take(&self) -> bool {
        let mut state = self.0.lock().unwrap_or_else(|e| e.into_inner());
        std::mem::take(&mut state.0)
    }
    pub async fn wait(&self, deadline: impl Future) {
        let mut deadline = std::pin::pin!(deadline);
        std::future::poll_fn(|cx| {
            let expired = deadline.as_mut().poll(cx).is_ready();
            let mut state = self.0.lock().unwrap_or_else(|e| e.into_inner());
            if expired || state.0 {
                state.1 = None;
                Poll::Ready(())
            } else {
                state.1 = Some(cx.waker().clone());
                Poll::Pending
            }
        })
        .await
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn burst_is_delivered_to_each_window_once() {
        let first = Changes::listen();
        let second = Changes::listen();
        wake();
        wake();
        assert!(first.take() && second.take());
        let isolated = Changes::default();
        assert!(!isolated.take());
    }
}
