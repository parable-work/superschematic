//! The bounded queue between a subscription's runs and its transport
//! (#927): an SSE body's frames or a multiplexed socket's.
//!
//! A frame waits here until the transport takes it. The queue holds at
//! most `max_frames` frames and `max_bytes` bytes, as the TypeScript and Go
//! runtimes' do. A frame past either limit is refused with
//! [`PushError::Full`], and the stream ends as a slow consumer: its sender
//! drops the backlog and queues the closing frames alone
//! ([`OutboundSender::close_with`]), which the transport then sends. A
//! terminal frame ([`OutboundSender::push_terminal`]) is never held to the
//! limits, so a stream's last word always reaches the client.

use std::collections::VecDeque;
use std::pin::Pin;
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::task::{Context, Poll, Waker};

use tokio::sync::mpsc::error::TryRecvError;
use tokio::sync::Notify;

/// Why a frame was not queued.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PushError {
    /// The queue is at its frame or byte limit: the consumer fell behind.
    Full,
    /// The stream ended, or its consumer went away.
    Closed,
}

struct State<T> {
    frames: VecDeque<(T, usize)>,
    bytes: usize,
    max_frames: usize,
    max_bytes: usize,
    /// No frame is queued any more; the receiver ends once it took the
    /// frames already queued.
    finished: bool,
    receiver_gone: bool,
    senders: usize,
    waker: Option<Waker>,
}

struct Shared<T> {
    state: Mutex<State<T>>,
    receiver_gone: Notify,
}

impl<T> Shared<T> {
    fn lock(&self) -> MutexGuard<'_, State<T>> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

/// Makes a queue of at most `max_frames` frames (at least 1) and
/// `max_bytes` bytes (at least 1).
pub fn outbound_queue<T>(
    max_frames: usize,
    max_bytes: usize,
) -> (OutboundSender<T>, OutboundReceiver<T>) {
    let shared = Arc::new(Shared {
        state: Mutex::new(State {
            frames: VecDeque::new(),
            bytes: 0,
            max_frames: max_frames.max(1),
            max_bytes: max_bytes.max(1),
            finished: false,
            receiver_gone: false,
            senders: 1,
            waker: None,
        }),
        receiver_gone: Notify::new(),
    });
    (
        OutboundSender {
            shared: Arc::clone(&shared),
        },
        OutboundReceiver { shared },
    )
}

/// The runs' end of the queue. The stream ends when the last sender is
/// dropped or calls [`OutboundSender::close_with`].
pub struct OutboundSender<T> {
    shared: Arc<Shared<T>>,
}

impl<T> Clone for OutboundSender<T> {
    fn clone(&self) -> Self {
        self.shared.lock().senders += 1;
        Self {
            shared: Arc::clone(&self.shared),
        }
    }
}

impl<T> Drop for OutboundSender<T> {
    fn drop(&mut self) {
        let waker = {
            let mut state = self.shared.lock();
            state.senders -= 1;
            if state.senders > 0 {
                return;
            }
            state.finished = true;
            state.waker.take()
        };
        if let Some(waker) = waker {
            waker.wake();
        }
    }
}

impl<T> OutboundSender<T> {
    /// Queues `frame` of `size` bytes, held to the queue's limits.
    pub fn push(&self, frame: T, size: usize) -> Result<(), PushError> {
        self.enqueue(frame, size, false)
    }

    /// Queues a frame that ends the stream or a subscription, past the
    /// queue's limits.
    pub fn push_terminal(&self, frame: T, size: usize) -> Result<(), PushError> {
        self.enqueue(frame, size, true)
    }

    fn enqueue(&self, frame: T, size: usize, terminal: bool) -> Result<(), PushError> {
        let waker = {
            let mut state = self.shared.lock();
            if state.finished || state.receiver_gone {
                return Err(PushError::Closed);
            }
            // A frame bigger than the byte limit still goes to a consumer
            // that has taken every frame before it, as TypeScript's does.
            if !terminal
                && !state.frames.is_empty()
                && (state.frames.len() >= state.max_frames
                    || state.bytes.saturating_add(size) > state.max_bytes)
            {
                return Err(PushError::Full);
            }
            state.frames.push_back((frame, size));
            state.bytes = state.bytes.saturating_add(size);
            state.waker.take()
        };
        if let Some(waker) = waker {
            waker.wake();
        }
        Ok(())
    }

    /// Ends the stream as a slow consumer's: drops every frame still
    /// queued, queues `closing` alone, and queues nothing after it. Returns
    /// false when the stream had ended already.
    pub fn close_with(&self, closing: impl IntoIterator<Item = (T, usize)>) -> bool {
        let waker = {
            let mut state = self.shared.lock();
            if state.finished || state.receiver_gone {
                return false;
            }
            state.frames.clear();
            state.bytes = 0;
            for (frame, size) in closing {
                state.frames.push_back((frame, size));
                state.bytes = state.bytes.saturating_add(size);
            }
            state.finished = true;
            state.waker.take()
        };
        if let Some(waker) = waker {
            waker.wake();
        }
        true
    }

    /// Ends the stream once the receiver took the frames already queued.
    pub fn finish(&self) {
        let waker = {
            let mut state = self.shared.lock();
            state.finished = true;
            state.waker.take()
        };
        if let Some(waker) = waker {
            waker.wake();
        }
    }

    /// Whether the stream ended or its consumer went away.
    pub fn is_closed(&self) -> bool {
        let state = self.shared.lock();
        state.finished || state.receiver_gone
    }

    /// Waits until the consumer goes away.
    pub async fn closed(&self) {
        loop {
            let notified = self.shared.receiver_gone.notified();
            tokio::pin!(notified);
            notified.as_mut().enable();
            if self.shared.lock().receiver_gone {
                return;
            }
            notified.await;
        }
    }
}

/// The transport's end of the queue.
pub struct OutboundReceiver<T> {
    shared: Arc<Shared<T>>,
}

impl<T> Drop for OutboundReceiver<T> {
    fn drop(&mut self) {
        {
            let mut state = self.shared.lock();
            state.receiver_gone = true;
            state.frames.clear();
            state.bytes = 0;
        }
        self.shared.receiver_gone.notify_waiters();
    }
}

impl<T> OutboundReceiver<T> {
    /// The next frame, or `Ready(None)` once the stream ended and its
    /// frames were taken.
    pub fn poll_recv(&mut self, cx: &mut Context<'_>) -> Poll<Option<T>> {
        let mut state = self.shared.lock();
        if let Some((frame, size)) = state.frames.pop_front() {
            state.bytes = state.bytes.saturating_sub(size);
            return Poll::Ready(Some(frame));
        }
        if state.finished {
            return Poll::Ready(None);
        }
        state.waker = Some(cx.waker().clone());
        Poll::Pending
    }

    /// Waits for the next frame; `None` once the stream ended.
    pub async fn recv(&mut self) -> Option<T> {
        std::future::poll_fn(|cx| self.poll_recv(cx)).await
    }

    /// The next frame if one is queued.
    pub fn try_recv(&mut self) -> Result<T, TryRecvError> {
        let mut state = self.shared.lock();
        if let Some((frame, size)) = state.frames.pop_front() {
            state.bytes = state.bytes.saturating_sub(size);
            return Ok(frame);
        }
        if state.finished {
            Err(TryRecvError::Disconnected)
        } else {
            Err(TryRecvError::Empty)
        }
    }

    /// How many frames wait to be taken.
    pub fn len(&self) -> usize {
        self.shared.lock().frames.len()
    }

    /// Whether no frame waits to be taken.
    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }
}

impl<T> futures_core::Stream for OutboundReceiver<T> {
    type Item = T;

    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<T>> {
        self.get_mut().poll_recv(cx)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn a_full_queue_refuses_and_closes_with_its_last_frame() {
        let (tx, mut rx) = outbound_queue::<&str>(2, 1024);
        assert_eq!(tx.push("a", 1), Ok(()));
        assert_eq!(tx.push("b", 1), Ok(()));
        assert_eq!(tx.push("c", 1), Err(PushError::Full));
        assert!(tx.close_with([("closed", 6)]));
        assert_eq!(tx.push("d", 1), Err(PushError::Closed));
        assert_eq!(rx.recv().await, Some("closed"));
        assert_eq!(rx.recv().await, None);
    }

    #[tokio::test]
    async fn bytes_bound_the_queue_and_terminal_frames_pass_it() {
        let (tx, mut rx) = outbound_queue::<&str>(10, 4);
        assert_eq!(tx.push("abc", 3), Ok(()));
        assert_eq!(tx.push("de", 2), Err(PushError::Full));
        assert_eq!(tx.push_terminal("error", 5), Ok(()));
        assert_eq!(rx.recv().await, Some("abc"));
        assert_eq!(rx.recv().await, Some("error"));
        // An empty queue takes a frame past the byte limit.
        assert_eq!(tx.push("too big", 7), Ok(()));
        drop(tx);
        assert_eq!(rx.recv().await, Some("too big"));
        assert_eq!(rx.recv().await, None);
    }

    #[tokio::test]
    async fn the_sender_hears_the_receiver_go() {
        let (tx, rx) = outbound_queue::<&str>(1, 1);
        let waiter = tokio::spawn(async move {
            tx.closed().await;
            tx.push("late", 1)
        });
        tokio::task::yield_now().await;
        drop(rx);
        assert_eq!(waiter.await.unwrap(), Err(PushError::Closed));
    }
}
