-- Seed test data for UI verification
-- Run: sqlite3 .dev/toplist.db < .dev/seed.sql

-- Clear existing data
DELETE FROM matches;
DELETE FROM songs;
DELETE FROM unmatched;
DELETE FROM lists;
DELETE FROM settings;

-- Create a test list in 'active' status (ranking in progress)
INSERT INTO lists (id, name, source, top_n, pool_size, status, stable_streak, last_top)
VALUES (1, 'All-time favorites', 'koito', 10, 20, 'active', 7, '');

-- Insert 20 test songs with varying ratings
INSERT INTO songs (list_id, jf_id, title, artist, album, duration_ms, play_count, rating, matches, track_number, disc_number) VALUES
(1, 'jf001', 'Bohemian Rhapsody', 'Queen', 'A Night at the Opera', 355000, 142, 1720, 8, 1, 1),
(1, 'jf002', 'Stairway to Heaven', 'Led Zeppelin', 'Led Zeppelin IV', 482000, 98, 1685, 7, 1, 1),
(1, 'jf003', 'Hotel California', 'Eagles', 'Hotel California', 391000, 87, 1650, 6, 1, 1),
(1, 'jf004', 'Imagine', 'John Lennon', 'Imagine', 183000, 76, 1620, 6, 1, 1),
(1, 'jf005', 'Hey Jude', 'The Beatles', 'Hey Jude', 431000, 65, 1590, 5, 1, 1),
(1, 'jf006', 'Smells Like Teen Spirit', 'Nirvana', 'Nevermind', 301000, 58, 1560, 5, 1, 1),
(1, 'jf007', 'Billie Jean', 'Michael Jackson', 'Thriller', 294000, 52, 1540, 4, 1, 1),
(1, 'jf008', 'Wonderwall', 'Oasis', 'Morning Glory', 258000, 47, 1510, 4, 1, 1),
(1, 'jf009', 'Sweet Child O Mine', 'Guns N Roses', 'Appetite for Destruction', 356000, 43, 1490, 4, 1, 1),
(1, 'jf010', 'Back in Black', 'AC/DC', 'Back in Black', 255000, 39, 1470, 3, 1, 1),
(1, 'jf011', 'Comfortably Numb', 'Pink Floyd', 'The Wall', 382000, 35, 1450, 3, 1, 1),
(1, 'jf012', 'Don''t Stop Believin', 'Journey', 'Escape', 251000, 31, 1430, 3, 1, 1),
(1, 'jf013', 'Africa', 'Toto', 'Toto IV', 295000, 28, 1410, 2, 1, 1),
(1, 'jf014', 'Livin on a Prayer', 'Bon Jovi', 'Slippery When Wet', 249000, 25, 1390, 2, 1, 1),
(1, 'jf015', 'Sweet Caroline', 'Neil Diamond', 'Brother Love''s Travelling', 125000, 22, 1370, 2, 1, 1),
(1, 'jf016', 'Take On Me', 'a-ha', 'Hunting High and Low', 225000, 19, 1350, 2, 1, 1),
(1, 'jf017', 'Under Pressure', 'Queen & David Bowie', 'Hot Space', 246000, 16, 1330, 1, 1, 1),
(1, 'jf018', 'Another One Bites the Dust', 'Queen', 'The Game', 215000, 14, 1310, 1, 1, 1),
(1, 'jf019', 'Everlong', 'Foo Fighters', 'The Colour and the Shape', 250000, 12, 1290, 1, 1, 1),
(1, 'jf020', 'Zombie', 'The Cranberries', 'No Need to Argue', 306000, 10, 1270, 1, 1, 1);

-- Insert some matches to build history
INSERT INTO matches (list_id, left_id, right_id, winner) VALUES
(1, 1, 2, 1), (1, 1, 3, 1), (1, 2, 3, 2), (1, 1, 4, 1), (1, 2, 4, 2),
(1, 3, 4, 3), (1, 1, 5, 1), (1, 2, 5, 2), (1, 5, 6, 5), (1, 6, 7, 6),
(1, 7, 8, 7), (1, 8, 9, 8), (1, 9, 10, 9), (1, 10, 11, 10), (1, 11, 12, 11),
(1, 12, 13, 12), (1, 13, 14, 13), (1, 14, 15, 14), (1, 15, 16, 15), (1, 16, 17, 16);

-- Also create a 'pooling' list with empty pool for empty state testing
INSERT INTO lists (id, name, source, top_n, pool_size, status, stable_streak)
VALUES (2, 'Chill vibes', 'lastfm', 15, 50, 'pooling', 0);

-- And a 'done' list
INSERT INTO lists (id, name, source, top_n, pool_size, status, stable_streak)
VALUES (3, 'Road trip', 'jellyfin', 5, 10, 'done', 20);

INSERT INTO songs (list_id, jf_id, title, artist, album, duration_ms, play_count, rating, matches) VALUES
(3, 'jf101', 'Life is a Highway', 'Tom Cochrane', 'Coyote Moon', 267000, 45, 1680, 10),
(3, 'jf102', 'On the Road Again', 'Willie Nelson', 'Honeysuckle Rose', 149000, 38, 1620, 8),
(3, 'jf103', 'Born to Run', 'Bruce Springsteen', 'Born to Run', 270000, 32, 1580, 7),
(3, 'jf104', 'Fast Car', 'Tracy Chapman', 'Tracy Chapman', 296000, 28, 1540, 6),
(3, 'jf105', 'Route 66', 'Nat King Cole', 'The King Cole Trio', 160000, 22, 1500, 5);

-- Matches for the done list (song IDs 21-25 after autoincrement from list 1's 1-20)
INSERT INTO matches (list_id, left_id, right_id, winner) VALUES
(3, 21, 22, 21), (3, 21, 23, 21), (3, 22, 23, 22), (3, 21, 24, 21), (3, 22, 24, 22),
(3, 23, 24, 23), (3, 21, 25, 21), (3, 22, 25, 22), (3, 23, 25, 23), (3, 24, 25, 24);

-- A list one match away from done: stable_streak=19, last_top matches current top.
-- List 4 songs get IDs 26-31. Top 4 by rating: 26,27,28,29.
-- Playing a match between IDs 30,31 (rating 1400,1350) won't change the top 4.
INSERT INTO lists (id, name, source, top_n, pool_size, status, stable_streak, last_top)
VALUES (4, 'Almost done', 'koito', 4, 6, 'active', 19, '26,27,28,29');

INSERT INTO songs (list_id, jf_id, title, artist, album, duration_ms, play_count, rating, matches) VALUES
(4, 'jf201', 'Song A', 'Artist 1', 'Album X', 200000, 50, 1600, 6),
(4, 'jf202', 'Song B', 'Artist 2', 'Album X', 200000, 45, 1550, 6),
(4, 'jf203', 'Song C', 'Artist 3', 'Album Y', 200000, 40, 1500, 6),
(4, 'jf204', 'Song D', 'Artist 4', 'Album Y', 200000, 35, 1450, 6),
(4, 'jf205', 'Song E', 'Artist 5', 'Album Z', 200000, 30, 1400, 6),
(4, 'jf206', 'Song F', 'Artist 6', 'Album Z', 200000, 25, 1350, 6);
