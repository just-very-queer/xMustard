class Sample
  # cx cyclo=1 cog=0 nest=0
  def plain(a)
    a + 1
  end

  # cx cyclo=4 cog=6 nest=3
  def nested(xs)
    n = 0
    for x in xs
      if x > 0
        while n < x
          n += 1
        end
      end
    end
    n
  end

  # cx cyclo=4 cog=4 nest=1
  def grade(n)
    if n > 90
      "a"
    elsif n > 80
      "b"
    elsif n > 70
      "c"
    else
      "d"
    end
  end

  # cx cyclo=5 cog=4 nest=1
  def logic(a, b, c, d)
    if a && b || c && d
      return true
    end
    false
  end

  # cx cyclo=3 cog=1 nest=1
  def kind(n)
    case n
    when 1
      "one"
    when 2
      "two"
    else
      "many"
    end
  end

  # cx cyclo=2 cog=2 nest=1
  def fact(n)
    if n <= 1
      return 1
    end
    n * fact(n - 1)
  end

  # cx cyclo=3 cog=3 nest=2
  def safe
    yield
  rescue ArgumentError => e
    e.message ? 1 : 0
  end

  # cx cyclo=3 cog=5 nest=3
  def each(xs)
    n = 0
    xs.each do |x|
      while x > 0
        if x.even?
          n += 1
        end
        x -= 1
      end
    end
    n
  end

  # cx cyclo=1 cog=0 nest=0
  def empty
  end
end
