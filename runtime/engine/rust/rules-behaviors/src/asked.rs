//! A hook can ask for the next reads or locks of many items in one round.
//! The core records each missing answer as it is requested. Keep the first
//! wait and go on with independent items, using the typed reads so local
//! rows, pending writes and the command's own spec remain visible.

use superschematic_rules::{Hook, Stop};

#[derive(Default)]
pub(crate) struct Asked(Option<Stop>);

impl Asked {
    pub(crate) fn take<T>(&mut self, answer: Hook<T>) -> Hook<Option<T>> {
        match answer {
            Ok(value) => Ok(Some(value)),
            Err(stop) if stop.is_waiting() => {
                self.0.get_or_insert(stop);
                Ok(None)
            }
            Err(stop) => Err(stop),
        }
    }

    pub(crate) fn done(&mut self) -> Hook<()> {
        self.0.take().map_or(Ok(()), Err)
    }
}
