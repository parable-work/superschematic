//! Staffed time over the same local intervals as Calendar. A skipped wall
//! minute contributes nothing and both passes through a repeated minute
//! count. Holidays close the whole local date before conversion to instants.

use std::collections::BTreeSet;

use jiff::{civil::Date, tz::TimeZone};
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::calendar::time::{
    merge, weekday, zone, Offsets, WeekHours, DAY_MS, EARLIEST_MS, LATEST_MS,
};
use crate::supply::Interval;

/// Stored verbatim with each cycle. Only reopening adopts a new policy.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Policy {
    pub calendar_version: String,
    pub target_ms: i64,
    pub warning_ms: Option<i64>,
    time_zone: String,
    hours: Value,
    #[serde(default)]
    holidays: Vec<String>,
}

pub(super) struct Calendar {
    zone: TimeZone,
    hours: WeekHours,
    holidays: BTreeSet<i64>,
}

impl Policy {
    pub fn calendar(&self) -> Result<Calendar, String> {
        if self
            .warning_ms
            .is_some_and(|warning| warning >= self.target_ms)
        {
            return Err("warningMs must be less than targetMs".into());
        }
        let zone = zone(&self.time_zone).ok_or_else(|| {
            format!(
                "timeZone {:?} is not a bundled IANA time zone",
                self.time_zone
            )
        })?;
        let hours = WeekHours::parse(&self.hours)
            .map_err(|problem| format!("hours{}: {}", problem.path, problem.message))?;
        if hours.is_closed() {
            return Err("hours must include at least one staffed interval".into());
        }
        let mut holidays = BTreeSet::new();
        for text in &self.holidays {
            let day: Date = text
                .parse()
                .map_err(|_| format!("invalid holiday {text:?}"))?;
            holidays.insert(day.duration_since(jiff::civil::date(1970, 1, 1)).as_secs() / 86_400);
        }
        Ok(Calendar {
            zone,
            hours,
            holidays,
        })
    }
}

impl Calendar {
    // Process one month at a time so a sparse calendar does not require
    // materializing years of intervals. Clip after merging: even adjacent
    // ranges can interleave during a daylight saving fold.
    fn intervals(&self, start: i64, end: i64) -> impl Iterator<Item = Interval> + '_ {
        const WINDOW: i64 = 28 * DAY_MS;
        (start..end).step_by(WINDOW as usize).flat_map(move |from| {
            let to = (from + WINDOW).min(end);
            let offsets = Offsets::over(&self.zone, from, to);
            let first = offsets.wall(from).div_euclid(DAY_MS) - 1;
            let last = offsets.wall(to).div_euclid(DAY_MS) + 1;
            let mut intervals = Vec::new();
            for day in first..=last {
                if self.holidays.contains(&day) {
                    continue;
                }
                let midnight = day * DAY_MS;
                for range in &self.hours.days[weekday(day)] {
                    intervals
                        .extend(offsets.instants(midnight + range.open, midnight + range.close));
                }
            }
            merge(intervals).into_iter().filter_map(move |interval| {
                let start_ms = interval.start_ms.max(from);
                let end_ms = interval.end_ms.min(to);
                (start_ms < end_ms).then_some(Interval { start_ms, end_ms })
            })
        })
    }

    pub fn elapsed(&self, start: i64, end: i64) -> i64 {
        self.intervals(start.max(EARLIEST_MS), end.min(LATEST_MS))
            .map(|interval| interval.end_ms - interval.start_ms)
            .sum()
    }

    pub fn due_at(&self, start: i64, mut remaining: i64) -> Result<i64, &'static str> {
        if !(EARLIEST_MS..LATEST_MS).contains(&start) {
            return Err("start is outside Calendar's supported range");
        }
        for interval in self.intervals(start, LATEST_MS) {
            let available = interval.end_ms - interval.start_ms;
            if remaining <= available {
                return Ok(interval.start_ms + remaining);
            }
            remaining -= available;
        }
        Err("deadline exceeds Calendar's supported range")
    }
}
